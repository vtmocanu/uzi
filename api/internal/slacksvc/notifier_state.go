package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/runpresentation"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The run-state DM seam (PRDs #25/#122/#268): handle turns a run-state transition
// into the root/gate/question/milestone renderers and the thread blocks.

// isCrossCheckChild: a cross_check child never gets a standalone run-state or health DM
// (#3628); a plan check's gate reason, when present, is shown on the parent's gate card
// (PRD #2149 D10), and a code check reports on the merge request (PRD #2170). Both
// handle and handleHealth return on it before resolving delivery, so a child creates
// no root, edits no root and threads no reply.
func isCrossCheckChild(rc store.GetSlackRunContextRow) bool { return rc.Kind == runkind.CrossCheck }

// handle processes one transition: resolve the owner's delivery target, then
// post the root DM (first time) or edit it and thread the outcome. Every failure
// path logs redacted and returns — a run is never affected.
func (n *Notifier) handle(ctx context.Context, ev stateEvent) {
	// On a terminal transition — for EVERY run kind — free any chat turn-streaming
	// state so the maps track only in-flight runs (PRD #191 M3). Deferred so it runs
	// after the render/handleChat call on all paths; a frame that trails this is caught
	// by setupChatConvo's terminal check + the evict-cap.
	if isTerminalStatus(ev.status) {
		defer n.evictChatConvo(ev.runID)
		defer n.forgetRoot(ev.runID)
		defer func() { delete(n.qcards, ev.runID) }()
		defer delete(n.siGates, ev.runID)
	}
	if ev.reconcile {
		n.handleReconcile(ctx, ev.runID)
		return
	}
	rc, err := n.store.GetSlackRunContext(ctx, ev.runID)
	if err != nil {
		// No row: GetSlackRunContext INNER-JOINs repos, so a repo-less run yields
		// ErrNoRows here. A CHAT run (PRD #191 M2b) may still have a Slack-anchored DM
		// to update — fall back to the repo-less chat path. A judge/self_improve run,
		// or a run deleted out from under us, is not a chat and skips silently there.
		if errors.Is(err, pgx.ErrNoRows) {
			n.handleChat(ctx, ev)
			return
		}
		n.logf("load run context", err)
		return
	}
	if isCrossCheckChild(rc) {
		return
	}
	// PRD #46 Decision 6: a judge or self_improve run's OWN state transitions are not
	// user-facing run events — suppress them from the run-state DM path. A judge run is
	// repo-less and already yields ErrNoRows above; a self_improve run is repo-ful, so
	// it needs this explicit skip. The judge "review ready" / self-improve "MR opened"
	// notifications are a SEPARATE notifier event, not this run-state rendering. The one exception
	// is a self_improve run parked at its plan approval gate, a real human gate that would
	// otherwise be invisible: it gets a standalone DM with no card or anchor
	// (selfimprove_gate.go). Every other self_improve transition, and every judge one, is still
	// dropped.
	if rc.Kind == runkind.SelfImprove {
		if ev.status == "awaiting_approval" && rc.Status == "awaiting_approval" {
			n.handleSelfImproveGate(ctx, rc)
		}
		return
	}
	if rc.Kind == runkind.Judge {
		return
	}
	if !n.deliverable(ctx, rc.UserID) {
		return // unlinked, opted out, deactivated, unconfirmed or unproven → drop
	}

	base, _ := n.baseURL(ctx)
	// One preferences and quiet-window read per event, shared by every pass: a re-drive after an
	// anchor swap decides on the same choice the first pass did. The read is made here, whether or
	// not a pass needs it, as it was before quiet hours existed (PRD #4849: one read per state event).
	view := n.viewFor(ctx, rc.UserID)
	view()
	for pass := 0; pass < maxAnchorPasses; pass++ {
		if n.handlePass(ctx, rc, base, view) != stepMoved {
			return
		}
	}
	n.logger.Warn("slack notifier: anchor kept moving, leaving the rest to the next event", "run", rc.ID.String())
}

// handlePass drives one state event against the run's anchor as stored now. It reports stepMoved
// when the anchor was replaced mid-event: the swap reset the gate and question, so the caller
// drives the event again from the stored state and the gate and question re-post into the new
// root's thread. view is the owner's notification preferences and quiet window, read once for the
// whole event.
func (n *Notifier) handlePass(ctx context.Context, rc store.GetSlackRunContextRow, base string, view viewFn) step {
	// Issue #1324: a publication-phase forge park announces and stamps like a provider hold
	// (post first, stamp only after a delivered post), under its own park kind.
	pp := n.publicationParkOf(ctx, rc)
	blocks, fallback := rootBlocks(rc, base)
	if pp != nil && pp.hold {
		blocks, fallback = rootBlocksLabelled(rc, base, "⚠️", "Needs your attention · publishing held")
	}
	announced := providerHold(rc) || pp != nil
	render := func() (string, []slack.Block) { return fallback, blocks }

	existing, err := n.store.GetSlackRunMessage(ctx, rc.ID)
	carded := n.cardActive()
	var anchor store.SlackRunMessage
	switch {
	case errors.Is(err, pgx.ErrNoRows) && carded:
		// One writer (PRD #4845): the card writer creates the root and then enqueues a
		// reconcile, which re-posts only the open gate, question or pending close against the new
		// anchor (park, publication and terminal replies dropped before the root exists are the
		// accepted O6 edge, PRD D32).
		n.markCard(rc.ID, cardEventPrio(rc.Status))
		return stepStop
	case errors.Is(err, pgx.ErrNoRows):
		saved, recorded, st := n.postFirstRoot(ctx, rc, fallback, blocks, "")
		if st != stepOK {
			return st
		}
		anchor = saved
		// The first root announces the park (PRD #1116). Provider holds require a
		// saved anchor before stamping delivery; other parks retain the legacy
		// marker attempt even when the anchor write fails.
		switch {
		case pp != nil:
			// A publication park also carries its own thread line (the hold's reason), posted
			// to the fresh root; the marker is stamped only after it is delivered.
			tblocks, tfallback, _ := publicationThreadBlocks(rc, *pp, base)
			// This first-root branch runs only without the live card (the card case returned above),
			// and Card only needs the card, so Card only never holds this line today. A quiet window
			// can still defer it (PRD #4850), so the line goes through the same gate as every other
			// thread post and the marker below is given whether it was skipped.
			pclass := classOfParkReply(rc, pp, nil)
			info := n.newInfoPost(view, rc, threadDeferItem(rc, pp, pclass), n.holdsBackRun(view().prefs, pclass, rc))
			st, perr := n.sendAnchored(ctx, rc, &anchor, render, info.op(ctx, func(ch string) error {
				_, e := n.poster.PostBlocks(ctx, ch, anchor.RootTs, tfallback, tblocks)
				return e
			}))
			if st != stepOK {
				return st
			}
			if perr != nil {
				n.logf("post thread event", perr)
			} else if recorded {
				if st := n.recordLimitPause(ctx, rc, anchor.ChannelID, anchor.RootTs, pp, info.skipped()); st != stepOK {
					return st
				}
			}
		case !announced || recorded:
			if st := n.recordLimitPause(ctx, rc, anchor.ChannelID, anchor.RootTs, nil, false); st != stepOK {
				return st
			}
		}
	case err != nil:
		n.logf("load anchor", err)
		return stepStop
	default:
		anchor = existing
		if carded {
			n.markCard(rc.ID, cardEventPrio(rc.Status)) // the card writer owns the root
		} else if st := n.updateRoot(ctx, rc, &anchor, render); st != stepOK {
			return st
		}
		// State events are serial, but can be late or repeated. The fetched hold and
		// its status_since identify the announcement, rather than ev.status.
		// A publication park is identified by its owner episode (pp.at), not status_since:
		// each automatic retry re-parks with a fresh status_since.
		announcedKind, announcedAt := "paused", rc.StatusSince
		if pp != nil {
			announcedKind, announcedAt = pp.kind(), pp.at
		}
		holdAnnounced := announced && existing.ParkKind.String == announcedKind &&
			existing.LimitPausedAt.Valid && announcedAt.Valid &&
			existing.LimitPausedAt.Time.Equal(announcedAt.Time)
		// The thread line is composed only when it can be posted: an already-announced hold
		// posts nothing, so it loads no weekly-limit snapshot either.
		var (
			tblocks   []slack.Block
			tfallback string
			tok       bool
			// tclass is the preference class of the line; a line that is not classified here is
			// attention, which no preference holds back (a quiet window can defer it).
			tclass = classAttention
			// broadcast marks the run's terminal reply (the post classOfTerminal classifies):
			// it is posted with reply_broadcast so it also shows in the DM timeline (#5022).
			broadcast bool
		)
		if !holdAnnounced {
			if pp != nil {
				tblocks, tfallback, tok = publicationThreadBlocks(rc, *pp, base)
				tclass = classOfParkReply(rc, pp, nil)
			} else {
				wl := n.weeklyLimitFor(ctx, rc)
				tblocks, tfallback, tok = renderThreadBlocks(rc, base, wl)
				switch {
				case !tok:
				case rc.Status == "completed":
					// Issue #3813: disclose a failed advisory Code cross-check on this same message.
					advisory, aerr := n.codeCrossCheckAdvisoryErr(ctx, rc)
					if aerr != nil {
						n.logf("load code cross-check summary", aerr)
					}
					tblocks, tfallback = withCodeCrossCheckAdvisory(tblocks, tfallback, advisory)
					tclass = classOfTerminal(rc, advisory, aerr != nil)
					broadcast = true
				case isTerminalStatus(rc.Status):
					tclass = classOfTerminal(rc, "", false)
					broadcast = true
				default:
					tclass = classOfParkReply(rc, nil, wl)
				}
			}
		}
		// Card only holds a configurable line back by posting nothing for it, and a quiet window
		// defers it (PRD #4850); either way the markers below advance as they would after a
		// delivery (PRD D4), so switching back to Ping me or the window ending replays nothing.
		held := tok && !holdAnnounced && n.holdsBackRun(view().prefs, tclass, rc)
		info := n.newInfoPost(view, rc, threadDeferItem(rc, pp, tclass), held)
		// An episode whose timed park reply Card only (or a quiet window) already held back is not
		// announced late because the owner has since switched to Ping me or the window ended (PRD
		// D-i). The comparison is with this episode's start, never a flag: the marker of an older,
		// resumed episode is stale.
		replayed := tok && !holdAnnounced && pp == nil && rc.Status == "limit_wait" && tclass == classProgress &&
			rc.StatusSince.Valid && anchor.ParkSuppressedAt.Valid && anchor.ParkSuppressedAt.Time.Equal(rc.StatusSince.Time)
		if tok && !holdAnnounced && !replayed {
			st, perr := n.sendAnchored(ctx, rc, &anchor, render, info.op(ctx, func(ch string) error {
				var e error
				if broadcast {
					_, e = n.poster.PostThreadBroadcast(ctx, ch, anchor.RootTs, tfallback, tblocks)
				} else {
					_, e = n.poster.PostBlocks(ctx, ch, anchor.RootTs, tfallback, tblocks)
				}
				return e
			}))
			if st != stepOK {
				return st
			}
			if perr != nil {
				n.logf("post thread event", perr)
			} else if announced {
				// For provider holds and publication parks, replace the prior marker only
				// after delivery; a failed post stays retryable and a duplicate needs no write.
				if st := n.recordLimitPause(ctx, rc, anchor.ChannelID, anchor.RootTs, pp, false); st != stepOK {
					return st
				}
			}
		}
		// Resume-then-progress: consume a PRIOR park's marker before the milestone
		// line (PRD #1116). Nonprovider parks retain the legacy recordLimitPause
		// call after handleLimitResume, including when their thread post fails.
		if st := n.handleLimitResume(ctx, rc, &anchor, render, base, view); st != stepOK {
			return st
		}
		if !announced {
			// A timed park whose reply Card only held back, or a quiet window deferred, is stamped
			// with the episode it held back (SetSlackRunLimitPauseSuppressed), so a later Ping me
			// (or the window ending) does not announce it. This marker is written after
			// handleLimitResume above, exactly as when Card only holds the reply.
			if st := n.recordLimitPause(ctx, rc, anchor.ChannelID, anchor.RootTs, nil, info.skipped() && rc.Status == "limit_wait"); st != stepOK {
				return st
			}
		}
		if st := n.handleMilestone(ctx, rc, &anchor, render, view); st != stepOK {
			return st
		}
	}

	if st := n.handleGate(ctx, rc, &anchor, render, base, view); st != stepOK {
		return st
	}
	return n.handleQuestion(ctx, rc, &anchor, render, base, view)
}

// recordLimitPause stamps the pending park's start onto the run's anchor when this
// event IS a park, so the later resume can read how long it waited and dedupe against a
// redelivered running report (PRD #1116). It records ANY park kind (PRD #1190): the
// usage-limit park (limit_wait) AND the owner-requested park (paused), which reuse the
// same marker and the same ▶️ Resumed reply on the first running after. Best-effort: a
// failure is logged and never affects the run. The value is the run's own status_since —
// the exact instant SetRunLimitWait/SetRunPaused stamped the park (runtime.sql); promotion
// re-stamps status_since, so copying it here is what preserves the pause start.
// status_since is NOT NULL on runs (migration 00163); the now() fallback is belt-and-braces
// for a row that predates it.
//
// It also records WHICH park this was in park_kind (PRD #1190) — the run's own status at the
// park, guaranteed here to be "limit_wait" or "paused" — so handleLimitResume can word the
// resume reply honestly (an owner pause never says "· usage limit cleared").
//
// Issue #1324: a publication-phase forge park (pp non-nil) is recorded under park_kind
// 'forge_publication' (timed wait) or 'forge_publication_hold' (owner hold), valued at the owner
// episode's start rather than status_since, so automatic retries are not new parks. Only the hold
// kind posts a resume line. The column has no CHECK, and forge parks without a publication phase
// stay unrecorded.
//
// held (PRD #4849) marks a timed limit_wait park whose thread reply was not posted on purpose:
// the callers pass held || deferred (infoPost.skipped), so the owner's Card-only preference and a
// quiet window (PRD #4850) both count. The marker and park_kind are then written together with
// park_suppressed_at, the episode held back, in one statement. It has no effect for any other
// park: a held-back timed publication park is stamped as usual and its late re-post is deduped
// elsewhere (holdAnnounced on the owner episode), and paused holds are never held back.
//
// It reports stepStop when the fenced write matched no row (the anchor moved), so the caller ends
// the event; every other outcome is stepOK.
func (n *Notifier) recordLimitPause(ctx context.Context, rc store.GetSlackRunContextRow, channel, root string, pp *publicationPark, held bool) step {
	kind := rc.Status
	at := rc.StatusSince
	switch {
	case pp != nil && rc.Status == "recovery_wait":
		kind, at = pp.kind(), pp.at
	case rc.Status != "limit_wait" && rc.Status != "paused":
		return stepOK
	}
	if !at.Valid {
		at = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	}
	var err error
	if held && pp == nil && kind == "limit_wait" && n.prefs != nil {
		_, err = n.prefs.SetSlackRunLimitPauseSuppressed(ctx, store.SetSlackRunLimitPauseSuppressedParams{RunID: rc.ID, ChannelID: channel, RootTs: root, At: at, ParkKind: pgconv.Text(kind)})
	} else {
		_, err = n.store.SetSlackRunLimitPause(ctx, store.SetSlackRunLimitPauseParams{RunID: rc.ID, ChannelID: channel, RootTs: root, At: at, ParkKind: pgconv.Text(kind)})
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return stepStop
		}
		n.logf("record limit pause", err)
	}
	return stepOK
}

// handleLimitResume posts the ▶️ Resumed thread reply the first time a parked run is
// running again, then consumes the anchor's park marker with a compare-and-swap so a
// redelivered running report (heartbeat, milestone progress, summary re-broadcast) can
// never re-post it (PRD #1116). It is anchor-driven, NOT a renderThreadBlocks status arm:
// a status arm would fire on every running broadcast; the durable marker is the notifier's
// only memory that a park is still awaiting its resume line (the stateEvent carries no
// previous status). Post-then-clear is at-least-once: a crash between the post and the CAS
// duplicates one line on the next event rather than losing the resume.
//
// With the marker NULL this is a no-op. On the resume itself (running) it posts and clears;
// on a transition that lands straight in a gate / question / terminal state it clears the
// marker SILENTLY (that surface's own post already tells the owner the run is back — D4),
// so the NEXT park/resume cycle still posts; on a not-yet-working status (queued, claimed,
// re-park, pool_wait) it leaves the marker (D3).
//
// All best-effort: a failure is logged (redacted) and never affects the run.
func (n *Notifier) handleLimitResume(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage, render func() (string, []slack.Block), base string, view viewFn) step {
	if !anchor.LimitPausedAt.Valid {
		return stepOK
	}
	switch rc.Status {
	case "running":
		// A timed publication wait ends by automatic retry, which is not news: keep its marker
		// (so a re-park of the same episode is not re-announced) and post nothing. Only an owner
		// hold's Resume, recorded under the hold kind, posts the resume line.
		if anchor.ParkKind.String == parkKindForgePublication {
			return stepOK
		}
		waited := time.Since(anchor.LimitPausedAt.Time)
		hasWait := waited >= 0 && waited <= maxPlausibleWait
		// PRD #1247 M9 (D14): if a credential switch was APPLIED during THIS park cycle, name the
		// new token in the resume DM. The evidence is the committed 'credential_switch' run message
		// (durable + immutable, unlike run_credential_epochs.applied_at, which a same-generation
		// retry refreshes), scoped to this cycle by created_at > the anchor's park-start.
		switchedTo := n.credentialSwitchLabelSince(ctx, rc.ID, anchor.LimitPausedAt)
		// anchor.ParkKind records which park set this marker (PRD #1190). NULL/empty on a
		// legacy row written before the column existed reads as a usage-limit park, keeping
		// the exact #1116 wording.
		blocks, fallback := resumeThreadBlocks(rc, waited, hasWait, base, anchor.ParkKind.String, switchedTo)
		// Card only holds a plain resume back (classOfResume); a resume that names a credential
		// switch is not held back by it. A quiet window defers either one (the plain resume as
		// progress:<run>, the switch as switch:<run>). The marker is cleared whether the line was
		// posted, held back or deferred.
		rclass := classOfResume(switchedTo)
		item := deferItem{rclass, keyProgress(rc.ID), "resumed"}
		if switchedTo != "" {
			item.key = keySwitch(rc.ID)
		}
		info := n.newInfoPost(view, rc, item, n.holdsBackRun(view().prefs, rclass, rc))
		st, perr := n.sendAnchored(ctx, rc, anchor, render, info.op(ctx, func(ch string) error {
			_, e := n.poster.PostBlocks(ctx, ch, anchor.RootTs, fallback, blocks)
			return e
		}))
		if st != stepOK {
			return st
		}
		if perr != nil {
			n.logf("post resume", perr)
			return stepOK // leave the marker set; the next running report retries
		}
		if _, err := n.store.ClearSlackRunLimitPause(ctx, store.ClearSlackRunLimitPauseParams{RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs, At: anchor.LimitPausedAt}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return stepStop
			}
			n.logf("clear limit pause", err)
		}
	case "awaiting_approval", "awaiting_input", "awaiting_followup", "completed", "failed", "cancelled":
		// The gate / question / terminal post the notifier makes on THIS same event already
		// carries the news; a second ▶️ Resumed line would be noise (D4). Clear silently so
		// the next park/resume cycle posts normally.
		if _, err := n.store.ClearSlackRunLimitPause(ctx, store.ClearSlackRunLimitPauseParams{RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs, At: anchor.LimitPausedAt}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return stepStop
			}
			n.logf("clear limit pause", err)
		}
	default:
		// queued, claimed, limit_wait, pool_wait, recovery_wait, paused: eligible again or
		// re-parked, but not working; leave the marker for the eventual running (D3).
	}
	return stepOK
}

// maxPlausibleWait bounds the rendered "waited" duration. A value above it (or negative)
// is not a real park — it is a lost-consume-event artifact (the marker survived a dropped
// terminal/gate event and a later running spanned it), so the waited fragment is omitted
// rather than invented. Equal to config.RunLimitMaxPark's default (RUN_LIMIT_MAX_PARK,
// api/internal/config/config.go — 8 days), duplicated as a constant because config is not
// reachable from slacksvc; if that default changes this should track it.
const maxPlausibleWait = 8 * 24 * time.Hour

// resumeThreadBlocks builds the ▶️ Resumed thread event (PRD #1116): a status section plus
// one context block carrying the waited duration, the pause count (from the second park),
// the in-progress milestone title, and the run deep link — each omitted when absent, none
// invented, every untrusted field escaped+scrubbed exactly like renderThreadBlocks does.
//
// parkKind (PRD #1190) is the anchor's recorded park kind, so the section header matches the
// park that was cleared: an owner pause reads a plain "▶️ *Resumed*", while a usage-limit park
// (parkKind "limit_wait" OR empty/NULL on a legacy row) keeps the exact #1116
// "▶️ *Resumed · usage limit cleared*" wording — the detail line (waited/working) is accurate
// for both and is unchanged.
//
// switchedTo (PRD #1247 M9, D14) is the label of a token switched to DURING this park cycle, or
// "" for none. When set it appends a "· now on <label>" fragment to the detail line — escaped and
// scrubbed like every other untrusted field — so a run that resumed on a different account says so.
func resumeThreadBlocks(rc store.GetSlackRunContextRow, waited time.Duration, hasWait bool, base, parkKind, switchedTo string) (blocks []slack.Block, fallback string) {
	repo := ScrubSecrets(EscapeMrkdwn(rc.PathWithNamespace))
	header := "▶️ *Resumed · usage limit cleared*"
	if providerGatewayPark(rc) {
		header = "▶️ *Resumed · provider gateway limit cleared*"
	}
	if parkKind == "paused" {
		header = "▶️ *Resumed*"
	}
	publication := isPublicationParkKind(parkKind)
	if publication {
		header = "▶️ *Resumed · publishing again*"
	}
	blocks = []slack.Block{threadSectionBlock(header)}

	var detail strings.Builder
	if hasWait {
		detail.WriteString("waited " + humanWait(waited))
	}
	// The usage-limit pause count and the in-progress milestone describe model work; a
	// publication retry does none, so neither is shown for it.
	if rc.LimitWaitCount > 1 && !publication {
		if detail.Len() > 0 {
			detail.WriteString(" ")
		}
		fmt.Fprintf(&detail, "(pause %d)", rc.LimitWaitCount)
	}
	if title := inProgressTitle(rc); title != "" && !publication {
		if detail.Len() > 0 {
			detail.WriteString(" · ")
		}
		detail.WriteString("working " + EscapeMrkdwn(title))
	}
	if switchedTo != "" {
		if detail.Len() > 0 {
			detail.WriteString(" · ")
		}
		// The label is untrusted user text — escaped here and scrubbed again with the whole
		// detail string below (ScrubSecrets), so no raw label reaches Slack mrkdwn.
		detail.WriteString("now on " + EscapeMrkdwn(switchedTo))
	}

	var ctxElems []slack.MixedElement
	if detail.Len() > 0 {
		ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets(detail.String())))
	}
	if u := runLink(base, rc.ID); u != "" {
		ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets("🔗 "+u)))
	}
	if len(ctxElems) > 0 {
		blocks = append(blocks, slack.NewContextBlock("slack_thread_resume_ctx", ctxElems...))
	}
	return blocks, fmt.Sprintf("Resumed · %s#%d", repo, iid(rc.IssueIid))
}

// credentialSwitchLabelSince returns the token label of a credential switch APPLIED during this
// park cycle, or "" for none (PRD #1247 M9, D14). The evidence is the newest 'credential_switch'
// run message minted after @since (the park-cycle anchor = the run's status_since at park). It is
// durable and immutable, so a later same-generation epoch re-record cannot re-attribute — the
// message's created_at, not run_credential_epochs.applied_at, anchors the cycle. Best-effort: no
// row (pgx.ErrNoRows) or a malformed payload yields "" (the DM is simply unchanged); a real query
// error is logged (redacted) and dropped, never affecting the run. A null/absent label in the
// payload also yields "" — an unlabelled token adds no "now on" line rather than an empty one.
func (n *Notifier) credentialSwitchLabelSince(ctx context.Context, runID uuid.UUID, since pgtype.Timestamptz) string {
	payload, err := n.store.GetLatestCredentialSwitchSince(ctx, store.GetLatestCredentialSwitchSinceParams{RunID: runID, Since: since})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("credential switch label", err)
		}
		return ""
	}
	var p struct {
		Label *string `json:"label"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		n.logf("parse credential switch payload", err)
		return ""
	}
	if p.Label == nil {
		return ""
	}
	return strings.TrimSpace(*p.Label)
}

// humanWait renders a park duration compactly: "<1m", "45m", "2h 13m", "3d 2h".
func humanWait(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// handleQuestion keeps the run's question card in step with the run (PRD #88 M3, PRD #4847).
// The notifier is the single writer of the card: it posts it when the run parks at
// awaiting_input, and edits it from the database (the anchor, the receipt, the run's state) to
// "Answer submitted" or "Question closed". The status is still the routing signal for a
// threaded reply; the card's buttons are bound to the question id and checked server-side.
//
// Dedupe is by question IDENTITY, not by a count and not by "is the run parked":
// awaiting_input is re-broadcast for the SAME question after a worker death (the run
// re-queues, the resumed worker re-parks re-using the question id), so a count-based
// key would post the card a second time while an identity comparison is a no-op across
// the requeue by construction. A genuinely new question carries a new id: the old card is
// edited to "Question closed" and the new one posts. A card posted again reads the receipt
// for its (run, question) first and renders "Answer submitted" when one exists.
//
// All best-effort: a failure is logged (redacted) and never affects the run.
func (n *Notifier) handleQuestion(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage, render func() (string, []slack.Block), base string, view viewFn) step {
	if rc.Status != "awaiting_input" {
		// The run left awaiting_input: whatever settled the question (a cancel, a requeue, the
		// deadline, another surface), the card no longer takes an answer. Nothing is attributed.
		n.syncQuestionCard(ctx, rc.ID, rc.UserID, *anchor, rc.Status, "")
		return stepOK
	}
	raw, err := n.store.GetLatestRunQuestion(ctx, rc.ID)
	if err != nil {
		// No row: the state report reached us before the question message was durable.
		// Waiting is correct — a later event re-drives this with the question present, and
		// posting "the run needs your answer" with no question would be worse than late.
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("load question", err)
		}
		return stepOK
	}
	q, ok := runquestion.Parse(raw)
	if !ok {
		n.logf("parse question payload", fmt.Errorf("run %s: unusable question payload", rc.ID))
		return stepOK
	}
	if anchor.QuestionID.Valid && anchor.QuestionID.String == q.QuestionID {
		// Already on screen in this thread: a re-park, not a new question. Bring the card up to
		// date only if it was edited away from what the database now says.
		trusted, stop := n.questionCardTrusted(ctx, rc.ID, q, *anchor)
		if stop {
			return stepOK
		}
		if trusted {
			n.syncQuestionCard(ctx, rc.ID, rc.UserID, *anchor, rc.Status, q.QuestionID)
			return stepOK
		}
		// The recorded card cannot be shown to render this payload (a legacy row with no digest, a
		// changed same-id payload, or a payload-less "Answer submitted" card with no receipt). Retire
		// it and fall through to post a fresh card below (issue #4869).
		cleared, err := n.store.ClearSlackRunQuestionIf(ctx, store.ClearSlackRunQuestionIfParams{
			RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
			QuestionID: anchor.QuestionID.String, QuestionTs: anchor.QuestionTs.String,
		})
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				n.logf("clear question card", err)
			}
			// ErrNoRows: the anchor moved or was already cleared. Any other error is a DB error,
			// logged above. Either way nothing is posted and a later pass retries.
			return stepOK
		}
		if oldTS := strings.TrimSpace(anchor.QuestionTs.String); oldTS != "" {
			blocks, fallback := questionRetiredBlocks()
			res := editVerified(ctx, n.verifier, n.store, n.poster, editOp{
				Kind: editQuestionRetired, RunID: rc.ID, OwnerID: rc.UserID, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs,
				TS: oldTS, Fallback: fallback, Blocks: blocks,
			})
			switch {
			case res.Err != nil:
				n.logf("retire edit failed", fmt.Errorf("run %s: retire edit not delivered (outcome %d): %v", rc.ID, res.Outcome, res.Err))
			case res.Outcome != editDelivered:
				// Skipped by the live-anchor or verified-DM check: best effort, nothing waits on it.
				n.logger.Warn(fmt.Sprintf("slack notifier: retire edit skipped (outcome %d): old card left as is", res.Outcome), "run", rc.ID)
			}
		}
		delete(n.qcards, rc.ID)
		*anchor = cleared
	}
	// A different question: the previous card (if any) is closed first.
	n.syncQuestionCard(ctx, rc.ID, rc.UserID, *anchor, rc.Status, q.QuestionID)

	// The digest recorded with the card is the digest of the payload the card RENDERS: an
	// "Answer submitted" card renders none, so it records the sentinel, never Digest(q).
	blocks, fallback, state := questionThreadBlocks(rc.ID, q, base), "The run needs your answer", openState(q)
	digest := runquestion.Digest(q)
	switch receipt, rerr := n.store.GetAnswerSubmissionReceipt(ctx, store.GetAnswerSubmissionReceiptParams{RunID: rc.ID, QuestionID: q.QuestionID}); {
	case rerr == nil:
		blocks, fallback = questionStateBlocks(false, receipt.AnswerLabel.String)
		state = submittedState(receipt)
		digest = runquestion.NoPayloadDigest
	case !errors.Is(rerr, pgx.ErrNoRows):
		n.logf("read question receipt", rerr)
		return stepOK // do not post a card whose answer state is unknown; a later event retries
	}
	// Quiet hours (PRD #4850): inside a window the owner opted decisions into, the card is deferred
	// instead of posted. A hold returns without posting or stamping the anchor, so the previous
	// question's card stays as it is, and every reconcile pass repeats this as a no-write upsert.
	if n.decisionDeferred(ctx, view, rc, deferItem{classOfQuestion, keyQuestion(rc.ID, q.QuestionID), "question"}) {
		return stepOK
	}
	var ts string
	st, err := n.sendAnchored(ctx, rc, anchor, render, func(ch string) error {
		var e error
		ts, e = n.poster.PostBlocks(ctx, ch, anchor.RootTs, fallback, blocks)
		return e
	})
	if st != stepOK {
		return st
	}
	if err != nil {
		n.logf("post question in thread", err)
		return stepOK // do not record it as posted; a later event retries
	}
	// The ts is recorded with the id because the replier orders inbound replies against
	// it — a reply before this card answers a superseded question. A post whose ts came
	// back empty is therefore worse than not recording at all: it would satisfy the
	// notifier's dedupe (never re-posting) while leaving every reply unbindable.
	if ts == "" {
		n.logf("record question", fmt.Errorf("run %s: question posted with no ts", rc.ID))
		return stepOK
	}
	if _, err := n.store.SetSlackRunQuestion(ctx, store.SetSlackRunQuestionParams{
		RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs, QuestionID: pgconv.Text(q.QuestionID), QuestionTs: pgconv.Text(ts),
		QuestionDigest: pgconv.Text(digest),
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return stepStop
		}
		n.logf("record question", err)
	} else {
		// A card the quiet policy deferred earlier is anchored now: only a write that recorded the
		// anchor counts (the statement re-checks that a live anchor shows the question).
		n.markQuestionAnchored(ctx, rc, q.QuestionID)
	}
	n.rememberQuestionCard(rc.ID, ts, state)
	n.markCard(rc.ID, PriorityDecision)
	return stepOK
}

// questionCardTrusted reports whether the card the anchor records for q's id can stand for q's
// current payload (issue #4869). The anchor's digest says what the card renders: a hex digest is
// trusted only when it equals Digest(q); NULL or empty is a legacy row and never trusted; the
// no-payload sentinel is trusted only while the receipt that made it an "Answer submitted" card
// still exists. stop is true when the receipt could not be read: the pass does nothing and a later
// event retries.
func (n *Notifier) questionCardTrusted(ctx context.Context, runID uuid.UUID, q runquestion.Payload, anchor store.SlackRunMessage) (trusted, stop bool) {
	if !anchor.QuestionDigest.Valid || anchor.QuestionDigest.String == "" {
		return false, false
	}
	if anchor.QuestionDigest.String != runquestion.NoPayloadDigest {
		return anchor.QuestionDigest.String == runquestion.Digest(q), false
	}
	_, err := n.store.GetAnswerSubmissionReceipt(ctx, store.GetAnswerSubmissionReceiptParams{RunID: runID, QuestionID: q.QuestionID})
	switch {
	case err == nil:
		return true, false
	case errors.Is(err, pgx.ErrNoRows):
		return false, false
	}
	n.logf("read question receipt", err)
	return false, true
}

// handleGate manages the approval-gate message's lifecycle on the notifier's
// (state-transition) side, now generation-aware for plan revision (PRD #41 Decision
// 10a/e). The run can sit at awaiting_approval across MULTIPLE plan generations (a
// revision re-gates without leaving the status), so "a gate is already open" is NOT a
// safe dedupe key — a redundant re-broadcast and a genuinely new plan version look
// identical by status alone. The authority is the plan generation: the count of
// kind='plan' run_messages, compared against the anchor's stored gate_generation.
//
//   - awaiting_approval, currentGen > storedGen → a NEW plan version: supersede the
//     prior gate (button-free edit) if one is open, post a FRESH gate + the plan into
//     the thread, and record gate_ts + gate_generation (generation-guarded).
//   - awaiting_approval, currentGen <= storedGen → a redundant re-broadcast of the
//     same version: return without posting (never spam, never re-post the plan).
//   - left awaiting_approval while a gate is open → resolved from another surface (web
//     UI, timeout, sweeper): close the gate message and clear the anchor
//     (cross-surface idempotency).
//
// All best-effort: a failure is logged (redacted) and never affects the run.
func (n *Notifier) handleGate(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage, render func() (string, []slack.Block), base string, view viewFn) step {
	gateOpen := anchor.GateTs.Valid && anchor.GateTs.String != ""

	if rc.Status == "awaiting_approval" {
		storedGen := int64(0)
		if anchor.GateGeneration.Valid {
			storedGen = int64(anchor.GateGeneration.Int32)
		}
		currentGen, err := n.store.CountRunPlanMessages(ctx, rc.ID)
		if err != nil {
			// Without a reliable plan-generation count we cannot tell a genuinely new plan
			// version from a redundant re-broadcast. The old fallback guessed storedGen+1 on
			// a closed gate, but that BURNS the next generation: it posts the current
			// (possibly still pre-revision) plan and records the guessed generation, so the
			// genuine v2 re-gate later reads currentGen == storedGen and is silently swallowed
			// — a gate showing the wrong plan version. Skip this event instead; the run is
			// unaffected (Slack is best-effort, the web gate is canonical) and a subsequent
			// state event re-drives handleGate with a working count.
			n.logf("count plan messages", err)
			return stepOK
		}
		if currentGen == 0 {
			// The worker flushes the `plan` run_message BEFORE it re-reports awaiting_approval
			// (§343), so a correctly-ordered gate always has currentGen>=1; a 0 means the plan
			// isn't flushed yet, so waiting (no gate with no plan) is correct, not a drop.
			return stepOK
		}
		if currentGen <= storedGen && !gateRevisionAdvanced(rc, *anchor) {
			// Redundant re-broadcast of a plan version already gated — never spam. It is still a
			// state event for the run, so an old stuck claim is reconciled on it (PRD #4847
			// decision 14); a young one is left to its live writer.
			if n.claimer != nil && n.gateDecider().claimIsStale(*anchor) {
				n.reconcileGate(ctx, rc.UserID, *anchor)
			}
			if !gateOpen || !anchor.GateClosePending {
				return stepOK
			}
			// The run is back at awaiting_approval on a gate whose close was marked pending (PRD
			// #4845): repair that close first.
			reset, st := n.repairPendingClose(ctx, rc, anchor, base)
			if !reset {
				return st
			}
			// The closed card could not be edited back and the gate was reset for a repost, so this
			// plan version has no card now: fall through to the fresh-gate path below.
			storedGen = 0
			gateOpen = false
		}

		// A genuinely new plan version. A claim on the prior card is reconciled first (PRD #4847
		// decision 13): the re-card write below is refused while a claim holds the anchor, so a
		// claimed card is never overwritten while its verdict may be in flight.
		if anchor.GateState.String == gateStateSubmitting {
			*anchor = n.reconcileGate(ctx, rc.UserID, *anchor)
			if anchor.GateState.String == gateStateSubmitting {
				// Still held (a young claim, or the lookup failed): nothing is posted that the
				// write below would have to refuse; a later state event retries.
				return stepOK
			}
			gateOpen = anchor.GateTs.Valid && anchor.GateTs.String != ""
		}
		// A verdict already recorded for this gate revision (the reconcile above may just have
		// settled it) is not asked for again: no fresh card for a decided gate.
		if gateDecidedFor(*anchor, rc.GateRevision) {
			return stepOK
		}
		// Quiet hours (PRD #4850): inside a window the owner opted decisions into, the plan and its
		// card are deferred instead of posted. A hold returns without posting anything or stamping
		// the anchor, so the previous revision's card stays open (a press on it is refused by the
		// revision check) and every reconcile pass repeats this as a no-write upsert. A run with no
		// allocated revision (gate_revision 0, a gate published before the api allocated revisions)
		// is never deferred: its card is stamped with a NULL revision (cardGateRevision), so no anchor
		// could ever show gate:<run>:0 and the pending row would never be anchored, only retried each
		// pass and listed as "waiting, posting failed". It posts as it always has.
		if rc.GateRevision > 0 && n.decisionDeferred(ctx, view, rc, deferItem{classOfGate, keyGate(rc.ID, rc.GateRevision), "gate"}) {
			return stepOK
		}

		// Slack gate parity (Decision 10): the plan itself now rides the thread, posted
		// FIRST so it reads above the gate buttons. Bound to THIS fresh-gate branch and
		// keyed by the same generation, so it is never posted on a redundant broadcast.
		// Skipped when the plan is empty (nothing to show). A failed plan post stops the
		// event before the gate card: a card without the plan above it asks the owner to
		// approve a plan they cannot see, and stamping the generation would swallow the
		// retry. Nothing is stamped, so the next event posts the plan, then the card.
		if plan := strings.TrimSpace(rc.PlanMd.String); rc.PlanMd.Valid && plan != "" {
			st, err := n.sendAnchored(ctx, rc, anchor, render, func(ch string) error {
				_, e := n.poster.PostBlocks(ctx, ch, anchor.RootTs, "Plan ready for review", planThreadBlocks(rc.ID, plan, base))
				return e
			})
			if st != stepOK {
				return st
			}
			if err != nil {
				n.logf("post plan in thread", err)
				return stepOK
			}
		}
		gateCard := n.openGateBlocks(ctx, rc, base)
		var ts string
		st, err := n.sendAnchored(ctx, rc, anchor, render, func(ch string) error {
			var e error
			ts, e = n.poster.PostBlocks(ctx, ch, anchor.RootTs, "Plan ready for review in uzi", gateCard)
			return e
		})
		if st != stepOK {
			return st
		}
		if err != nil {
			n.logf("post gate", err)
			return stepOK
		}
		// currentGen is a per-run plan-message count (small in practice); clamp before
		// narrowing so an implausibly large count saturates rather than wrapping to a
		// negative generation that could suppress a fresh gate. The explicit bound also
		// makes the cast provable to gosec G115 / CodeQL.
		//
		// A re-card driven by a revision advance at an unchanged plan-message count keeps the
		// stored generation (never lowers it): the guarded write admits an equal generation
		// only with a higher revision than the one stored.
		gen := max(currentGen, storedGen)
		if gen > math.MaxInt32 {
			gen = math.MaxInt32
		}
		if _, err := n.store.SetSlackRunGateGenUnclaimed(ctx, store.SetSlackRunGateGenUnclaimedParams{
			RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs, GateTs: pgconv.Text(ts), GateState: pgconv.Text(gateStateOpen),
			GateGeneration: pgtype.Int4{Int32: int32(gen), Valid: true},
			GateRevision:   cardGateRevision(rc.GateRevision),
		}); err != nil {
			// The anchor did not move to the new card: a newer card won, a claim took the anchor,
			// or the anchor itself moved (PRD #4845). The card just posted is a stray, retired here;
			// the prior card is left untouched, as the anchor still names it. No retry in this event.
			n.logf("record gate", err)
			// Retired only while the card is not the anchor's, in the verified DM.
			if res := n.editVerifiedCard(ctx, rc, editOp{
				Kind: editStray, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs, TS: ts,
				Fallback: "Plan gate superseded", Blocks: gateResolvedBlocks(gateRecardSupersededText),
			}); res.Err != nil && res.Outcome != editSkipped {
				n.logf("supersede unrecorded gate", res.Err)
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return stepStop
			}
			return stepOK
		}
		// A card the quiet policy deferred earlier is anchored now: only a write that recorded the
		// anchor counts (the statement re-checks that a live anchor shows the revision).
		n.markGateAnchored(ctx, rc)
		// The anchor now names the new card: only now is the prior one retired, button-free (the
		// pure-Slack revise flow already cleared gate_ts, so this fires mainly for a web-UI-driven
		// or timed-out revise).
		if gateOpen {
			// Retired only while the anchor names the new card, in the verified DM.
			if res := n.editVerifiedCard(ctx, rc, editOp{
				Kind: editPrior, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs, TS: anchor.GateTs.String, OtherTS: ts,
				Fallback: "Plan gate superseded", Blocks: gateResolvedBlocks(gateRecardSupersededText),
			}); res.Err != nil && res.Outcome != editSkipped {
				n.logf("supersede prior gate", res.Err)
			}
		}
		n.markCard(rc.ID, PriorityDecision)
		return stepOK
	}

	if anchor.GateState.String == gateStateSubmitting {
		// A claimed decision is reconciled, never closed over: the run may have left the gate
		// BECAUSE that decision landed, and the card should say which.
		*anchor = n.reconcileGate(ctx, rc.UserID, *anchor)
		if anchor.GateState.String == gateStateSubmitting {
			return stepOK
		}
		gateOpen = anchor.GateTs.Valid && anchor.GateTs.String != ""
	}
	if gateOpen {
		return n.closeGate(ctx, rc, anchor)
	}
	return stepOK
}

// closeGate closes the open gate card of a run that left awaiting_approval.
//
// With the live card active the close is durable (PRD #4845 module 4): the decision to close is
// first recorded as gate_close_pending, fenced to this gate, then the edit is made at decision
// priority and the gate cleared only after it landed. A denied, failed or rate-limited edit keeps
// gate_ts and the pending flag, and the writer's thread check enqueues a threadReconcile event
// that runs this again (a mark is also armed, and the due wake offers the reconcile directly, so
// a quiet run is retried too). Without the card the gate is cleared first and the card edited only
// when the clear wrote (closeGateUncarded).
//
// The clear is bound to the gate this call closes (ts and generation), so a newer card stamped
// meanwhile survives it. Both the pending mark and the clear are refused while a Slack gate claim
// holds the anchor (PRD #4847): a claimed decision is reconciled first, never closed over.
func (n *Notifier) closeGate(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage) step {
	if !n.cardActive() {
		return n.closeGateUncarded(ctx, rc, anchor)
	}
	closedTs, closedGen := anchor.GateTs, anchor.GateGeneration
	if n.cards.gateCloseWaiting(rc.ID, n.cards.now()) {
		return stepOK // backing off after a failed close; the wake armed with it comes back
	}
	// The mark must write: the edit below is justified by it. No row means the gate moved on, a
	// claim holds it, or the anchor moved; any other error makes no edit and retries soon.
	if _, err := n.cardStore.SetSlackGateClosePendingIf(ctx, store.SetSlackGateClosePendingIfParams{
		RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
		ExpectedGateTs: closedTs, ExpectedGateGeneration: closedGen,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return stepStop // nothing of ours to close
		}
		n.logf("mark gate close pending", err)
		n.markCardAfter(rc.ID, PriorityDecision, n.cards.now().Add(cardQueueRetry))
		return stepOK
	}
	res := n.editVerifiedCard(ctx, rc, editOp{
		Kind: editClose, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs, TS: closedTs.String, Generation: closedGen,
		Fallback: "Plan gate closed", Blocks: gateResolvedBlocks("Plan already handled — this gate is closed."),
	})
	switch {
	case res.Outcome == editSkipped && errors.Is(res.Err, ErrSlackBudgetDenied), res.Outcome == editRetryable:
		if res.Err != nil {
			n.logf("close gate", res.Err)
		}
		// Keep the gate and the pending mark: the close is retried, paced by the admission budget's
		// next token. The retry time lives apart from the card's dirty entry, so other marks are
		// served at once.
		at := n.cards.gateCloseRetryAt(rc.ID, n.nextAdmission(PriorityDecision))
		n.WakeAt(rc.ID, at, gateCloseWakePrefix+at.UTC().Format(time.RFC3339Nano))
		return stepOK
	case res.Outcome == editSkipped:
		// Nothing was sent (the owner is undeliverable or unproven, the DM is not the anchor's, or
		// the anchor no longer wants this edit): the gate is not cleared, and a mismatch asks the
		// card writer to replace the root.
		if res.Verdict == VerdictMismatch {
			n.markCard(rc.ID, PriorityStatus)
		}
		return stepOK
	case res.Outcome == editPermanent:
		n.logf("close gate", res.Err)
	}
	n.cards.gateCloseDone(rc.ID)
	if _, err := n.store.ClearSlackRunGateIf(ctx, store.ClearSlackRunGateIfParams{
		RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
		ExpectedGateTs: closedTs, ExpectedGateGeneration: closedGen,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		n.logf("clear gate", err)
	} else if err == nil {
		n.markCard(rc.ID, PriorityDecision)
	}
	return stepOK
}

// repairPendingClose repairs a gate whose close was marked pending but whose run is back at
// awaiting_approval on that same gate (PRD #4845). A gate whose revision was already decided stays
// closed and only loses its pending flag. Otherwise the card is edited back to the open gate:
// delivered clears the flag; a skipped or retryable edit keeps it for a later pass; a permanent
// failure resets the gate so a fresh card is posted, which is what reset reports.
func (n *Notifier) repairPendingClose(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage, base string) (reset bool, st step) {
	if n.cardStore == nil {
		return false, stepOK
	}
	// Backing off after a failed repair: the wake armed with it comes back, so a card pass, sweep
	// or redundant event in between makes no edit (the same back-off closeGate honours).
	if n.cards.gateCloseWaiting(rc.ID, n.cards.now()) {
		return false, stepOK
	}
	closedTs, closedGen := anchor.GateTs, anchor.GateGeneration
	clearFlag := func() step {
		n.cards.gateCloseDone(rc.ID)
		if _, err := n.cardStore.ClearSlackGateClosePendingIf(ctx, store.ClearSlackGateClosePendingIfParams{
			RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
			ExpectedGateTs: closedTs, ExpectedGateGeneration: closedGen,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			n.logf("clear gate close pending", err)
		}
		return stepOK
	}
	if gateDecidedFor(*anchor, rc.GateRevision) {
		return false, clearFlag()
	}
	res := n.editVerifiedCard(ctx, rc, editOp{
		Kind: editClose, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs, TS: closedTs.String, Generation: closedGen,
		Fallback: "Plan ready for review in uzi", Blocks: n.openGateBlocks(ctx, rc, base),
	})
	switch {
	case res.Outcome == editDelivered:
		return false, clearFlag()
	case res.Outcome == editPermanent:
		n.logf("reopen gate card", res.Err)
		n.cards.gateCloseDone(rc.ID)
		row, err := n.cardStore.ResetSlackGateForRepost(ctx, store.ResetSlackGateForRepostParams{
			RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
			ExpectedGateTs: closedTs, ExpectedGateGeneration: closedGen,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, stepStop
			}
			n.logf("reset gate for repost", err)
			return false, stepOK
		}
		*anchor = row
		return true, stepOK
	case res.Outcome == editRetryable, res.Outcome == editSkipped && errors.Is(res.Err, ErrSlackBudgetDenied):
		if res.Err != nil {
			n.logf("reopen gate card", res.Err)
		}
		at := n.cards.gateCloseRetryAt(rc.ID, n.nextAdmission(PriorityDecision))
		n.WakeAt(rc.ID, at, gateCloseWakePrefix+at.UTC().Format(time.RFC3339Nano))
	case res.Outcome == editSkipped && res.Verdict == VerdictMismatch:
		// The owner's DM moved: ask the card writer to replace the root.
		n.markCard(rc.ID, PriorityStatus)
	}
	// Skipped or retryable: the flag stays, and the sweep and the writer's thread check retry it.
	return false, stepOK
}

// gateDecidedFor reports whether the anchor already records a verdict for the gate revision.
func gateDecidedFor(anchor store.SlackRunMessage, revision int64) bool {
	return anchor.GateDecidedRevision.Valid && anchor.GateDecidedRevision.Int64 >= revision
}

// openGateBlocks renders the open gate card for rc. Only the persisted reason describes the gate; a
// cleared reason after human revision must not imply checker unavailability.
func (n *Notifier) openGateBlocks(ctx context.Context, rc store.GetSlackRunContextRow, base string) []slack.Block {
	crossCheckReason, requestedSource := "", ""
	if run, rerr := n.store.GetRunByID(ctx, rc.ID); rerr != nil {
		n.logf("load gate cross-check reason", rerr)
	} else {
		requestedSource = run.AgentSourceRequested.String
		if (run.PlanCrossCheckRequired || run.PlanCrossCheckGated) && run.PlanCrossCheckGateReason.Valid {
			crossCheckReason = run.PlanCrossCheckGateReason.String
			if run.PlanCrossCheckGated && crossCheckReason == "worker_unsupported" {
				crossCheckReason = "unavailable, not supported on this worker"
			}
			// The sub-code is meaningful only for this reason; gateCrossCheckReason
			// sanitises the combined text.
			if crossCheckReason == "planning_diff_refused" && run.PlanCrossCheckDiffRefusal.Valid {
				crossCheckReason += " (" + run.PlanCrossCheckDiffRefusal.String + ")"
			}
			// Issue #5146: say how many rounds ran and what the final check reported (counts
			// only); without a current revise row the reason stays "revisions exhausted".
			if crossCheckReason == "revisions_exhausted" {
				if line := n.exhaustedCrossCheckLine(ctx, run); line != "" {
					crossCheckReason = line
				}
			}
		}
		if crossCheckReason == "" && run.PlanCrossCheckGated {
			crossCheckReason = n.gatedCrossCheckLine(ctx, run)
		}
	}
	return gateBlocks(rc.ID, base, rc.RepoAgentNames, rc.RepoAgentFolder, requestedSource, crossCheckReason)
}

// gateDecider builds the shared decision flow over the notifier's collaborators, for reconciling a
// claim: the notifier edits cards through the same verifier as every other writer.
func (n *Notifier) gateDecider() *gateDecider {
	return newGateDecider(n.claimer, n.store, n.poster, n.verifier, n.logger)
}

// editVerifiedCard is editVerified for a card of rc's run: the owner and run come from rc.
func (n *Notifier) editVerifiedCard(ctx context.Context, rc store.GetSlackRunContextRow, op editOp) editResult {
	op.RunID, op.OwnerID = rc.ID, rc.UserID
	return editVerified(ctx, n.verifier, n.store, n.poster, op)
}

// closeGateUncarded is closeGate without the live card. It clears first, fenced on the gate_ts
// and gate_state this event observed and on the caller's anchor, and edits the card only when the
// clear wrote: a claim taken or a settle landed since the anchor was read refuses the clear (no
// row), and a close edit on that card would overwrite the claimant's card text (PRD #4847).
func (n *Notifier) closeGateUncarded(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage) step {
	closedTs := anchor.GateTs
	if _, err := n.store.ClearSlackRunGateObserved(ctx, store.ClearSlackRunGateObservedParams{
		RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs, GateTs: anchor.GateTs, GateState: anchor.GateState,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return stepStop
		}
		n.logf("clear gate", err)
		return stepOK
	}
	// The gate is already cleared, so the edit's predicate is that the anchor no longer names it.
	if res := n.editVerifiedCard(ctx, rc, editOp{
		Kind: editAfterClear, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs, TS: closedTs.String,
		Fallback: "Plan gate closed", Blocks: gateResolvedBlocks("Plan already handled — this gate is closed."),
	}); res.Err != nil {
		n.logf("close gate", res.Err)
	}
	return stepOK
}

// reconcileGate reconciles the anchor's gate claim now and returns the anchor as it stands
// afterwards (the input anchor when it cannot be re-read or there is no claimer).
func (n *Notifier) reconcileGate(ctx context.Context, ownerID uuid.UUID, anchor store.SlackRunMessage) store.SlackRunMessage {
	if n.claimer == nil {
		return anchor
	}
	n.gateDecider().reconcile(ctx, ownerID, anchor)
	fresh, err := n.store.GetSlackRunMessage(ctx, anchor.RunID)
	if err != nil {
		n.logf("re-read anchor after reconcile", err)
		return anchor
	}
	return fresh
}

// gateRevisionAdvanced reports whether the run is now gated at a higher plan-gate revision than
// the anchor's card was stamped with (PRD #1795 M5 review). The generation guard alone misses
// one ordering: the worker saves plan N+1's run_message before it reports the N+1 gate, so a
// state event in that window reads the run at plan N / revision N while the plan-message count
// is already N+1, and posts a card for plan N at generation N+1. The real N+1 gate then arrives
// at the same count; without this check it is dropped as a re-broadcast, and every verdict on
// the stale card is refused with no newer card to turn to. A legacy anchor (NULL revision) reads
// as revision 0, so the first real revision at the same generation re-cards it once; the re-card
// stamps that revision, so a repeat event no longer advances. SQL twin: the equal-generation
// branch of SetSlackRunGateGen (COALESCE on both sides); keep them equivalent.
func gateRevisionAdvanced(rc store.GetSlackRunContextRow, anchor store.SlackRunMessage) bool {
	var stored int64
	if anchor.GateRevision.Valid {
		stored = anchor.GateRevision.Int64
	}
	return rc.GateRevision > stored
}

// cardGateRevision is the plan-gate revision a freshly posted gate card is stamped with (PRD
// #1795 M5): the run's gate_revision read in the same row as the plan the card renders. A run
// with no allocated revision (0: a gate published before the api allocated revisions) stamps
// NULL, so the card's verdicts are sent as legacy verdicts with no expected revision.
func cardGateRevision(rev int64) pgtype.Int8 {
	if rev <= 0 {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: rev, Valid: true}
}

// anchorGateRevision is the expected revision a verdict from the anchor's gate card carries:
// the revision the card was stamped with, or nil for a legacy card (NULL, or posted before the
// revision existed), which keeps the pre-#1795 unbound behaviour.
func anchorGateRevision(anchor store.SlackRunMessage) *int64 {
	if !anchor.GateRevision.Valid || anchor.GateRevision.Int64 <= 0 {
		return nil
	}
	rev := anchor.GateRevision.Int64
	return &rev
}

// rootBlocks builds the content-minimized run-status root as Block Kit (message
// family A, PRD #268 M2): a section carrying the status glyph + bold label, the
// repo#iid as inline code and the bold issue title; then a context block assembling —
// in order, and only for the elements that apply — the milestone counter, the MR/PR
// link, a health flag, and the Open-in-uzi deep link. No plan/diff — the plan is one
// click away. It returns the blocks plus the plain-text fallback (the OS-notification
// text): `{Label} · {repo}#{iid} — {title}`, never a raw title.
//
// The forge-controlled repo path and issue title are mrkdwn-escaped AND ScrubSecrets'd
// individually so they cannot inject a spoofed <url|label> link, a <@Uxxx> mention, or
// a leaked token into the DM. The deep-link and MR-link markup keeps its raw <url|label>
// mrkdwn (never EscapeMrkdwn'd — the base is operator-set, the id a uuid, and mrLink
// https-guards + escapes the forge URL), but each context string is still ScrubSecrets'd
// before it enters the block: blocks are not exempt from the outbound-scrub rule, and a
// scrub is a no-op on a clean URL. The context block is omitted entirely when no element
// applies (Slack rejects an empty one).
func rootBlocks(rc store.GetSlackRunContextRow, base string) (blocks []slack.Block, fallback string) {
	emoji, label := statusGlyph(rc)
	return rootBlocksLabelled(rc, base, emoji, label)
}

// rootBlocksLabelled is rootBlocks with the status glyph and label chosen by the caller. The
// publication owner hold uses it to read "Needs your attention", like a provider hold, because
// the phase that tells it from a timed wait is not on the context row statusGlyph sees.
func rootBlocksLabelled(rc store.GetSlackRunContextRow, base, emoji, label string) (blocks []slack.Block, fallback string) {
	repo := ScrubSecrets(EscapeMrkdwn(rc.PathWithNamespace))
	title := ScrubSecrets(EscapeMrkdwn(rc.IssueTitle))

	head := "*" + label + "*"
	if emoji != "" {
		head = emoji + " " + head
	}
	sectionText := fmt.Sprintf("%s\n`%s#%d` · *%s*", head, repo, iid(rc.IssueIid), title)
	blocks = []slack.Block{slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, sectionText, false, false), nil, nil)}

	var ctxElems []slack.MixedElement
	if detail := iterationStateDetail(rc); detail != "" {
		ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets(detail)))
	}
	if detail := providerStateDetail(rc); detail != "" {
		ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets(detail)))
	}
	if detail := spendLimitStateDetail(rc); detail != "" {
		ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets(detail)))
	}
	if done, total, ok := milestoneCounts(rc); ok {
		ctxElems = append(ctxElems, slack.NewTextBlockObject(slack.MarkdownType,
			fmt.Sprintf("🧩 %d/%d milestones", done, total), false, false))
	}
	if mr := mrContextElem(rc); mr != "" {
		ctxElems = append(ctxElems, slack.NewTextBlockObject(slack.MarkdownType, ScrubSecrets(mr), false, false))
	}
	if h := healthContextLabel(rc); h != "" {
		ctxElems = append(ctxElems, slack.NewTextBlockObject(slack.MarkdownType,
			"⚠️ "+ScrubSecrets(EscapeMrkdwn(h)), false, false))
	}
	if u := runURL(base, rc.ID); u != "" {
		ctxElems = append(ctxElems, slack.NewTextBlockObject(slack.MarkdownType,
			ScrubSecrets(fmt.Sprintf("🔗 <%s|Open in uzi>", u)), false, false))
	}
	if len(ctxElems) > 0 {
		blocks = append(blocks, slack.NewContextBlock("slack_run_root_ctx", ctxElems...))
	}

	fallback = fmt.Sprintf("%s · %s#%d — %s", label, repo, iid(rc.IssueIid), title)
	return blocks, fallback
}

// weeklyReserveHold reports a run the weekly usage reserve parked (PRD #3522): paused with the
// weekly_reserve hold. It is a system park, not an owner or lead pause, so the notices name the
// reserve and how it ends instead of the neutral owner-pause wording.
func weeklyReserveHold(rc store.GetSlackRunContextRow) bool {
	return glyphFactsOfRow(rc).weeklyReserveHold()
}

func providerHold(rc store.GetSlackRunContextRow) bool {
	return glyphFactsOfRow(rc).providerHold()
}

// providerStateDetail uses only the stored provider projection. Generic recovery
// never inherits provider wording from counters or a worker-supplied failure reason.
func providerStateDetail(rc store.GetSlackRunContextRow) string {
	hold := providerHold(rc)
	if !hold && (rc.Status != "recovery_wait" || !rc.RecoveryWaitCause.Valid || rc.RecoveryWaitCause.String != "provider_outage") {
		return ""
	}
	var parts []string
	if rc.ProviderParkCount > 0 {
		parts = append(parts, fmt.Sprintf("provider parks: %d", rc.ProviderParkCount))
	}
	if rc.ProviderParkStreakStartedAt.Valid {
		parts = append(parts, "streak started "+rc.ProviderParkStreakStartedAt.Time.UTC().Format(time.RFC3339))
	}
	if !hold && rc.RecoveryRetryNotBefore.Valid {
		parts = append(parts, "next retry "+rc.RecoveryRetryNotBefore.Time.UTC().Format(time.RFC3339))
	}
	if hold {
		parts = append(parts, "Automatic provider retries are on hold. Resume to try again, or Cancel from the run page.")
		done, _, milestones := milestoneCounts(rc)
		switch {
		case rc.Kind != runkind.Issue || rc.Interactive || !milestones:
			parts = append(parts, "Stop unavailable: requires a non-interactive milestone issue run.")
		case done < 1:
			parts = append(parts, "Stop unavailable: no completed milestones.")
		default:
			parts = append(parts, "To Stop: set the scope ceiling to completed milestones with `uzi run stop "+rc.ID.String()+"`, then Resume to finalize at that ceiling.")
		}
		parts = append(parts, "Retained work depends on the worker or a verified recovery capture.")
		if rc.Kind == runkind.Issue {
			parts = append(parts, "The issue claim remains held.")
		}
	}
	return strings.Join(parts, " · ")
}

// spendLimitCause is the recovery_wait cause of an owner-held Anthropic spend-limit hold (issue #3767).
const spendLimitCause = "anthropic_spend_limit"

func spendLimitHold(rc store.GetSlackRunContextRow) bool {
	return glyphFactsOfRow(rc).spendLimitHold()
}

// spendLimitStateDetail names the owner's ways out of an Anthropic spend-limit hold. The switch
// sentence is omitted on the lanes that cannot take a token override (the same set as
// validateCredentialOverrideOn in workersvc). It is static text: nothing from the worker's
// failure reason is rendered.
func spendLimitStateDetail(rc store.GetSlackRunContextRow) string {
	if !spendLimitHold(rc) {
		return ""
	}
	detail := "The Anthropic API spend limit was reached; this run waits for you. " +
		"Resume uses this run's current credential selection. If it still selects the capped token, raise the limit first."
	switch rc.Kind {
	case runkind.Chat, runkind.Judge, runkind.SelfImprove, runkind.Job:
	default:
		detail += " To choose another token now, use Switch token or `uzi run set-token`."
	}
	return detail + " Cancel from the run page."
}

// mrContextElem is the MR/PR context element for the root — `🔀 <url|MR !N>` in the
// run's own forge vocabulary (PR #N on Forgejo/GitHub), or "" when the run has no
// merge request yet. mrLink supplies the https-guarded, mrkdwn-escaped URL; the label
// is server-derived (a forge noun + iid), so there is nothing hostile to escape in it.
func mrContextElem(rc store.GetSlackRunContextRow) string {
	url := mrLink(rc)
	if url == "" {
		return ""
	}
	if rc.MrIid.Valid {
		return fmt.Sprintf("🔀 <%s|%s %s%d>", url, forgeMrAbbrev(rc.ForgeType), forgeMrRef(rc.ForgeType), rc.MrIid.Int64)
	}
	return fmt.Sprintf("🔀 <%s|View %s>", url, forgeMrAbbrev(rc.ForgeType))
}

// decodeMilestones decodes a runs.milestones_frozen jsonb array into a
// []apitypes.Milestone. A nil/empty/non-array value (a run with no milestones, or a
// malformed column) degrades to a nil slice — never a panic — so a no-milestone run
// renders exactly as today. apitypes is a stdlib-only leaf, so importing it here keeps
// slacksvc off workersvc (which would be an import cycle).
func decodeMilestones(raw []byte) []apitypes.Milestone {
	if len(raw) == 0 {
		return nil
	}
	var ms []apitypes.Milestone
	if err := json.Unmarshal(raw, &ms); err != nil {
		return nil
	}
	return ms
}

// decodeMilestoneIDs decodes a jsonb array of milestone ids (milestones_completed /
// milestones_in_progress) into a []string, degrading a nil/empty/non-array value to a
// nil slice.
func decodeMilestoneIDs(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil
	}
	return ids
}

// milestoneCounts derives a run's milestone progress from the frozen list and the
// completed-id set: total is len(frozen); done is the number of completed ids that are
// MEMBERS of the frozen list (a stale id referencing a milestone no longer frozen, or a
// duplicate, is not counted, so done can never exceed total). ok is false when the run
// has no frozen milestones, so every caller appends/posts nothing — the no-milestone run
// behaves exactly as today.
func milestoneCounts(rc store.GetSlackRunContextRow) (done, total int, ok bool) {
	frozen := decodeMilestones(rc.MilestonesFrozen)
	if len(frozen) == 0 {
		return 0, 0, false
	}
	inFrozen := make(map[string]struct{}, len(frozen))
	for _, m := range frozen {
		inFrozen[m.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(frozen))
	for _, id := range decodeMilestoneIDs(rc.MilestonesCompleted) {
		if _, member := inFrozen[id]; !member {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		done++
	}
	return done, len(frozen), true
}

// handleMilestone posts ONE `🧩 N/M` thread line when a milestone-structured run's
// completed COUNT strictly advances past the count the anchor last recorded (PRD #122
// M4). It is the milestone counterpart to handleGate/handleQuestion, bound to the
// existing-message branch of handle: the first post (the ErrNoRows branch) is the run's
// initial transition, which sets up the root and never a progress line.
//
// Dedup is on the COUNT, not on status: PublishState fires on every `running` report, so
// a redelivered event carries the same count and posts nothing, while a `+2` jump in one
// turn (1/7 → 3/7) posts ONE line and is not lost. The count-guarded setter refuses a
// regressing/equal write, so a slow drain can never re-spam.
//
// All best-effort: a failure is logged (redacted) and never affects the run.
func (n *Notifier) handleMilestone(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage, render func() (string, []slack.Block), view viewFn) step {
	done, total, ok := milestoneCounts(rc)
	if !ok {
		return stepOK
	}
	notified := 0
	if anchor.MilestonesNotifiedCompleted.Valid {
		notified = int(anchor.MilestonesNotifiedCompleted.Int32)
	}
	if done <= notified {
		return stepOK // no advance since the last line — a redelivered report, not new progress
	}

	line := fmt.Sprintf("🧩 %d/%d", done, total)
	if title := inProgressTitle(rc); title != "" {
		line += " · working " + EscapeMrkdwn(title)
	}
	// Card only holds the line back, and a quiet window defers it (progress:<run>); the count still
	// advances below either way, so switching back to Ping me or the window ending does not replay it.
	info := n.newInfoPost(view, rc, deferItem{classOfMilestone, keyProgress(rc.ID), "milestone"},
		n.holdsBackRun(view().prefs, classOfMilestone, rc))
	st, perr := n.sendAnchored(ctx, rc, anchor, render, info.op(ctx, func(ch string) error {
		_, e := n.poster.Post(ctx, ch, anchor.RootTs, ScrubSecrets(line))
		return e
	}))
	if st != stepOK {
		return st
	}
	if perr != nil {
		n.logf("post milestone progress", perr)
		return stepOK // do not advance the notified count; a later event retries
	}
	if _, err := n.store.SetSlackRunMilestoneNotified(ctx, store.SetSlackRunMilestoneNotifiedParams{
		RunID: rc.ID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs, Count: pgtype.Int4{Int32: int32(done), Valid: true}, //nolint:gosec // G115: done is a per-run milestone count, a small bounded value, never near int32 range
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return stepStop
		}
		n.logf("record milestone notified", err)
	}
	return stepOK
}

// inProgressTitle returns the human title of the first in-progress milestone that HAS a
// non-empty title in the frozen list (skipping any in-progress id that is unknown or has
// a blank title), or "" when nothing is in progress or no in-progress id resolves to a
// title — in which case the thread line drops its ` · working …` suffix. The title is
// UNTRUSTED display text, so the caller routes it through EscapeMrkdwn like every other field.
func inProgressTitle(rc store.GetSlackRunContextRow) string {
	ids := decodeMilestoneIDs(rc.MilestonesInProgress)
	if len(ids) == 0 {
		return ""
	}
	titles := make(map[string]string)
	for _, m := range decodeMilestones(rc.MilestonesFrozen) {
		titles[m.ID] = m.Title
	}
	for _, id := range ids {
		if t := strings.TrimSpace(titles[id]); t != "" {
			return t
		}
	}
	return ""
}

// renderThreadBlocks builds the threaded terminal-transition event as Block Kit
// (message family B, PRD #268 M3), or returns ok=false when the transition is not
// worth interrupting the owner for. Each event is a status section (canonical
// glyph + bold label) plus, where they apply, a context block carrying the MR link,
// the failure reason (a FULL section, never context), the park detail and the run
// deep link. The plain-text fallback is built from fixed labels + the escaped
// repo#iid, never a raw model/forge field alone.
//
// 🔴 THIS USED TO READ "for a terminal transition, or "" for a NON-TERMINAL one",
// and PRD #35 made that false: `limit_wait` is non-terminal and posts. Stated as a
// RULING rather than left to be rediscovered, because the old sentence is exactly
// what would make the next reader file the park case as a violation and delete it.
//
// The rule is "worth interrupting for", and terminality was only ever a proxy for
// it. What broke the proxy is a status that lasts HOURS BY DESIGN — the contract was
// written before one existed. The mechanism that forces the widening: the root line
// is EDITED, and a Slack edit raises no notification, so a park with no threaded post
// is never communicated at all. The user learns their run is idle by happening to
// look, having lost the window in which they might have cancelled it.
//
// TWO PROPERTIES BOUND THE WIDENING, and they are what make it safe rather than
// merely better — check any future non-terminal case against both:
//
//  1. It is bounded by construction. RUN_LIMIT_MAX_WAITS caps parks per run
//     (default 5), so a run can post this at most that many times over its life.
//  2. The RESUME posts EXACTLY ONCE per park (PRD #1116 D1, reversing the #268 M3
//     conclusion). The resume line is anchor-driven — keyed on this row's
//     `limit_paused_at` marker in handleLimitResume, NOT a `renderThreadBlocks` status
//     arm, because a status arm would fire on every `running` broadcast. So this
//     function STILL returns ok=false for `running`/`queued` on purpose (the resume is
//     posted elsewhere), and the per-run bound is now 2 × RUN_LIMIT_MAX_WAITS: one
//     pause line + one resume line per episode. The thread reads pause → resume →
//     (maybe) pause → resume, never a stream.
//
// A publication-phase forge park (issue #1324) keeps both properties by a different key: its
// parks are not counted by RUN_LIMIT_MAX_WAITS and every automatic retry re-parks, so it is
// announced once per owner episode (publication_wait_started_at), a hold once per hold, and only
// an owner Resume of a hold posts a resume line (see recordLimitPause and handleLimitResume).
//
// The worker-originated failure reason is untrusted free text with no source-side
// length bound, so it is ScrubSecrets'd, whole-blob EscapeMrkdwn'd, and length-bounded
// (boundReason) before it becomes its own section. The MR link and deep link keep their
// raw <url|label> markup (server/forge-derived, https-guarded), ScrubSecrets'd as a
// no-op-on-clean last line of defense.
func renderThreadBlocks(rc store.GetSlackRunContextRow, base string, wl *apitypes.WeeklyLimitDTO) (blocks []slack.Block, fallback string, ok bool) {
	repo := ScrubSecrets(EscapeMrkdwn(rc.PathWithNamespace))
	linkElem := func() (slack.MixedElement, bool) {
		if u := runLink(base, rc.ID); u != "" {
			return threadMrkdwnElem(ScrubSecrets("🔗 " + u)), true
		}
		return nil, false
	}

	switch slackHumanStopReason(rc) {
	case "cancelled":
		return cancelledThreadBlocks(linkElem), fmt.Sprintf("Cancelled · %s#%d", repo, iid(rc.IssueIid)), true
	case "plan_rejected":
		blocks = []slack.Block{threadSectionBlock("🚫 *Stopped (plan rejected)*")}
		if el, has := linkElem(); has {
			blocks = append(blocks, slack.NewContextBlock("slack_thread_plan_rejected_ctx", el))
		}
		return blocks, fmt.Sprintf("Stopped (plan rejected) · %s#%d", repo, iid(rc.IssueIid)), true
	}

	switch rc.Status {
	case "completed":
		// PRD #634 (surface-only): a run that completed because an operator scope
		// directive narrowed it lands as status='completed' AND stop_kind='scope_capped'
		// (m3). Slack SHOWS that partial — it adds no set-scope/stop control from Slack.
		// A normal completion (any other stop_kind, or NULL) is byte-identical to before.
		scopeCapped := rc.StopKind.Valid && rc.StopKind.String == "scope_capped"
		section := "✅ *Completed*"
		fallback := fmt.Sprintf("Completed · %s#%d", repo, iid(rc.IssueIid))
		if scopeCapped {
			section = "✅ *Completed — narrowed by operator scope directive*"
			fallback = fmt.Sprintf("Completed (scope-capped) · %s#%d", repo, iid(rc.IssueIid))
		}
		blocks = []slack.Block{threadSectionBlock(section)}
		var ctxElems []slack.MixedElement
		if scopeCapped {
			// Render the milestone COUNTS (N of M) — integers, so nothing to escape —
			// from the same decoders the running-thread lines use: the completed id set is
			// the numerator, the frozen {id,title} list the denominator.
			ctxElems = append(ctxElems, threadMrkdwnElem(fmt.Sprintf("%d of %d milestones",
				len(decodeMilestoneIDs(rc.MilestonesCompleted)), len(decodeMilestones(rc.MilestonesFrozen)))))
		}
		if mr := mrContextElem(rc); mr != "" {
			ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets(mr)))
		}
		if el, has := linkElem(); has {
			ctxElems = append(ctxElems, el)
		}
		if len(ctxElems) > 0 {
			blocks = append(blocks, slack.NewContextBlock("slack_thread_completed_ctx", ctxElems...))
		}
		return blocks, fallback, true

	case "failed":
		reason := strings.TrimSpace(rc.FailureReason.String)
		// issue #1418: a failed run whose committed work is human-landable reads
		// "❌ *Failed — needs landing*", mirroring the completed arm's scope-capped suffix.
		// unrecoverable/none fail exactly as before (plain "Failed").
		section := "❌ *Failed*"
		fallbackHead := "Failed"
		if slackLandingState(rc) == workersvc.LandingStateNeedsLanding {
			section = "❌ *Failed — needs landing*"
			fallbackHead = "Failed (needs landing)"
		}
		blocks = []slack.Block{threadSectionBlock(section)}
		fallback = fmt.Sprintf("%s · %s#%d", fallbackHead, repo, iid(rc.IssueIid))
		if reason != "" {
			esc := EscapeMrkdwn(ScrubSecrets(boundReason(reason)))
			blocks = append(blocks, threadSectionBlock(esc))
			fallback += " — " + esc
		}
		if el, has := linkElem(); has {
			blocks = append(blocks, slack.NewContextBlock("slack_thread_failed_ctx", el))
		}
		return blocks, fallback, true

	case "limit_wait":
		// The ONE non-terminal case, ruled rather than accidental. The reasoning and the
		// two properties that bound it live on this function's doc comment above, in one
		// place, so they cannot drift from the contract they amend.
		head, parkLabel := "⏸️ *Paused · usage limit*", "Paused · usage limit"
		if providerGatewayPark(rc) {
			head, parkLabel = "⏸️ *Waiting · provider gateway rate limit*", "Waiting · provider gateway rate limit"
		}
		blocks = []slack.Block{threadSectionBlock(head)}
		var ctxElems []slack.MixedElement
		if detail := limitWaitDetail(rc, wl); detail != "" {
			ctxElems = append(ctxElems, threadMrkdwnElem(ScrubSecrets(detail)))
		}
		if el, has := linkElem(); has {
			ctxElems = append(ctxElems, el)
		}
		if len(ctxElems) > 0 {
			blocks = append(blocks, slack.NewContextBlock("slack_thread_limit_ctx", ctxElems...))
		}
		return blocks, fmt.Sprintf("%s · %s#%d", parkLabel, repo, iid(rc.IssueIid)) + ScrubSecrets(weeklyLimitSuffix(wl, "")), true

	case "paused":
		if iterationHold(rc) {
			blocks = []slack.Block{threadSectionBlock("⚠️ *Iteration limit reached*"),
				slack.NewContextBlock("slack_thread_iteration_hold_ctx", threadMrkdwnElem(ScrubSecrets(iterationStateDetail(rc))))}
			if el, has := linkElem(); has {
				blocks = append(blocks, slack.NewContextBlock("slack_thread_iteration_link_ctx", el))
			}
			return blocks, fmt.Sprintf("Iteration limit reached · %s#%d", repo, iid(rc.IssueIid)), true
		}
		if providerHold(rc) {
			blocks = []slack.Block{threadSectionBlock("⚠️ *Needs your attention · provider unavailable*"),
				slack.NewContextBlock("slack_thread_provider_hold_ctx", threadMrkdwnElem(ScrubSecrets(providerStateDetail(rc))))}
			if el, has := linkElem(); has {
				blocks = append(blocks, slack.NewContextBlock("slack_thread_provider_link_ctx", el))
			}
			return blocks, fmt.Sprintf("Needs your attention · provider unavailable · %s#%d", repo, iid(rc.IssueIid)), true
		}
		if weeklyReserveHold(rc) {
			blocks = []slack.Block{threadSectionBlock("⏸️ *Paused · weekly usage reserve*")}
			var detail strings.Builder
			if n := len(decodeMilestoneIDs(rc.MilestonesCompleted)); n > 0 {
				fmt.Fprintf(&detail, "after milestone %d · ", n)
			}
			resume := "uzi run resume " + rc.ID.String()
			detail.WriteString("usage reached your weekly reserve threshold · resumes when usage drops below it, or override with `" + resume + "`")
			// The resume command is already in the sentence above, so the block adds its reason and
			// any other fix, never the same command twice.
			detail.WriteString(weeklyLimitSuffix(wl, resume))
			ctxElems := []slack.MixedElement{threadMrkdwnElem(ScrubSecrets(detail.String()))}
			if el, has := linkElem(); has {
				ctxElems = append(ctxElems, el)
			}
			blocks = append(blocks, slack.NewContextBlock("slack_thread_reserve_ctx", ctxElems...))
			return blocks, fmt.Sprintf("Paused · weekly usage reserve · %s#%d", repo, iid(rc.IssueIid)) + ScrubSecrets(weeklyLimitSuffix(wl, resume)), true
		}
		// PRD #1190 M1: an ordinary pause. The notifier has no pause-origin evidence, so
		// the header stays neutral about who paused the run. The last checkpoint-published
		// branch tip (checkpoint_tip) rides the detail as `checkpoint <short>` — its first 7
		// chars — when present, and is omitted when the run has published none (the "omit when
		// absent" convention); the resume hint names both surfaces. checkpoint_tip is worker-
		// supplied, so it is EscapeMrkdwn'd like every other such field before the whole detail
		// is ScrubSecrets'd. All non-terminal, like limit_wait above.
		blocks = []slack.Block{threadSectionBlock("‖ *Paused*")}
		var detail strings.Builder
		if n := len(decodeMilestoneIDs(rc.MilestonesCompleted)); n > 0 {
			fmt.Fprintf(&detail, "after milestone %d · ", n)
		}
		if tip := strings.TrimSpace(rc.CheckpointTip.String); tip != "" {
			short := tip
			if len(short) > 7 {
				short = short[:7]
			}
			detail.WriteString("checkpoint " + EscapeMrkdwn(short) + " · ")
		}
		detail.WriteString("resume from the run page or `uzi run resume " + rc.ID.String() + "`")
		ctxElems := []slack.MixedElement{threadMrkdwnElem(ScrubSecrets(detail.String()))}
		if el, has := linkElem(); has {
			ctxElems = append(ctxElems, el)
		}
		blocks = append(blocks, slack.NewContextBlock("slack_thread_paused_ctx", ctxElems...))
		return blocks, fmt.Sprintf("Paused · %s#%d", repo, iid(rc.IssueIid)), true

	default:
		return nil, "", false
	}
}

// cancelledThreadBlocks is the shared shape for a failed row stamped cancelled
// and a genuine cancelled status.
// A single 🚫 section plus the run deep link (when a base URL resolves).
func cancelledThreadBlocks(linkElem func() (slack.MixedElement, bool)) []slack.Block {
	blocks := []slack.Block{threadSectionBlock("🚫 *Cancelled*")}
	if el, has := linkElem(); has {
		blocks = append(blocks, slack.NewContextBlock("slack_thread_cancelled_ctx", el))
	}
	return blocks
}

// providerGatewayPark reports a provider-bound run's gateway-limit park (PRD #4320 module 5). The
// type is server-allowlisted, so an exact comparison to one fixed literal is the whole check.
func providerGatewayPark(rc store.GetSlackRunContextRow) bool {
	return glyphFactsOfRow(rc).providerGatewayPark()
}

// providerGatewayDetail is the context line of a provider gateway-limit park: when uzi retries (the
// reader-local date token, as the vendor park's), or that it waits for its owner when no retry time
// is recorded (the fourth gateway park onward). It names no subscription window or reset, and the
// provider's name is not on the run context row yet, so the line says "your provider".
func providerGatewayDetail(rc store.GetSlackRunContextRow) string {
	return providerGatewayDetailOf(parkFactsOfRow(rc, nil, "", false))
}

// providerGatewayDetailOf is providerGatewayDetail over parkFacts, so the card, the thread and the
// App Home word the park alike.
func providerGatewayDetailOf(f parkFacts) string {
	var b strings.Builder
	if f.RetryNotBefore != nil {
		fmt.Fprintf(&b, "your provider's gateway is rate limiting; retrying <!date^%d^{time}|%s>",
			f.RetryNotBefore.Unix(), f.RetryNotBefore.UTC().Format("15:04 MST"))
	} else {
		b.WriteString("your provider's gateway is rate limiting; waiting for you to resume from the run page or `uzi run resume " + f.ID.String() + "`")
	}
	if f.LimitWaitCount > 1 {
		fmt.Fprintf(&b, " (pause %d)", f.LimitWaitCount)
	}
	return b.String()
}

// limitWaitDetail renders ONLY the park detail suffix — the rate-limit type, the
// resume `<!date^…>` reader-local-time token, and the pause count — for the park
// thread event's context block; the head (`⏸️ Paused · usage limit`) is the section
// (PRD #268 M3, formerly limitWaitLabel which glued head+detail into one line).
//
// Every part is omitted when unknown rather than defaulted, exactly as the server's
// own failure-reason composition does — the line never claims a fact uzi does not
// have. A park with neither a window nor a stamp yields "", so the context block is
// just the deep link (or omitted when no base URL resolves).
func limitWaitDetail(rc store.GetSlackRunContextRow, wl *apitypes.WeeklyLimitDTO) string {
	if providerGatewayPark(rc) {
		return providerGatewayDetail(rc)
	}
	var b strings.Builder
	if rc.RateLimitType.Valid && rc.RateLimitType.String != "" {
		// EscapeMrkdwn even though workersvc has already allowlisted this to a
		// seven-member enum and 00091's CHECK backstops it. The escape costs nothing and
		// covers the exact population the CHECK exists for: a backfill, an admin tool, or
		// a later writer that bypassed the coercion.
		b.WriteString("(" + EscapeMrkdwn(rc.RateLimitType.String) + ")")
	}
	if rc.RetryNotBefore.Valid {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		// Slack's own date markup, so the timestamp renders in the READER's timezone
		// rather than the server's. The fallback after `|` is what Slack shows when it
		// cannot render the token, and it is UTC-explicit so a fallback is never
		// ambiguous about which zone it means.
		fmt.Fprintf(&b, "resumes <!date^%d^{time}|%s>",
			rc.RetryNotBefore.Time.Unix(), rc.RetryNotBefore.Time.UTC().Format("15:04 MST"))
	}
	if rc.LimitWaitCount > 1 {
		// Only from the SECOND park. "attempt 1" on a first park is noise; a rising
		// count is the signal that this run is burning its retry budget and may be about
		// to fail for good.
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "(pause %d)", rc.LimitWaitCount)
	}
	if suffix := weeklyLimitSuffix(wl, ""); suffix != "" {
		if b.Len() == 0 {
			suffix = strings.TrimPrefix(suffix, " · ")
		}
		b.WriteString(suffix)
	}
	return b.String()
}

// weeklyLimitSuffix is the park line's weekly-limit addition: " · <reason> · `<command>`", each part
// escaped for mrkdwn (the reason and the command carry owner-authored labels) and the command set in
// a code span so a label's own markers stay literal. It is empty for a nil
// block, so a park without one renders byte-identically to before. omitCommand names a command the
// line already shows; it is skipped in favour of the next fix with one. A fix whose label is not
// command-safe has no command: when no fix supplies one to show and some fix was withheld for that
// reason, the line says to rename the token in Settings to get a copyable command.
func weeklyLimitSuffix(wl *apitypes.WeeklyLimitDTO, omitCommand string) string {
	if wl == nil {
		return ""
	}
	out := " · " + EscapeMrkdwn(wl.ReasonText())
	withheld := false
	for _, f := range wl.Fix {
		if f.Command != "" && f.Command != omitCommand {
			// A Slack code span: the label inside the command may carry mrkdwn markers (a
			// label like _prod_ would otherwise render italic, and a copied command would then
			// name a different credential). Inside backticks the text is literal.
			return out + " · `" + EscapeMrkdwn(f.Command) + "`"
		}
		if f.Command == "" && f.CommandUnavailable != "" {
			withheld = true
		}
	}
	if withheld {
		out += " · " + EscapeMrkdwn("rename the token in Settings to get a copyable command")
	}
	return out
}

// weeklyLimitFor asks the wired weekly-limit source for the block of a seven_day limit_wait park or
// a weekly-reserve pause; every other state, and an unwired notifier, gets nil (no suffix).
func (n *Notifier) weeklyLimitFor(ctx context.Context, rc store.GetSlackRunContextRow) *apitypes.WeeklyLimitDTO {
	if n.weeklyLimit == nil {
		return nil
	}
	if !weeklyReserveHold(rc) && (rc.Status != "limit_wait" || !rc.RateLimitType.Valid || rc.RateLimitType.String != "seven_day") {
		return nil
	}
	return n.weeklyLimit(ctx, rc.ID)
}

// slackLandingState derives the run's landing_state bucket (issue #1418) from the Slack
// context row, via the ONE server-side derivation (workersvc.DeriveLandingState) — slacksvc
// never re-derives the human-landable set. Compose-time note: a no-preserved_patch run's
// recovery capture may still be uploading when this fires, so such a run can read
// "unrecoverable" here and settle to needs_landing later; the web/CLI re-derive live on each
// view. slacksvc reflects compose-time truth — an accepted, documented behaviour, not a bug.
func slackLandingState(rc store.GetSlackRunContextRow) string {
	var fo *string
	if rc.FailOrigin.Valid {
		v := rc.FailOrigin.String
		fo = &v
	}
	return workersvc.DeriveLandingState(fo, rc.HasPreservedPatch, rc.HasAvailableCapture)
}

// slackHumanStopReason converts nullable stop metadata for the shared classifier.
func slackHumanStopReason(rc store.GetSlackRunContextRow) string {
	stopKind := ""
	if rc.StopKind.Valid {
		stopKind = rc.StopKind.String
	}
	return runpresentation.HumanStopReason(rc.Status, stopKind)
}

// statusGlyph is the canonical (emoji, label) pair for a run's status on the root line
// (PRD #268 M2). Every glyph is emoji-presentation so the DM reads consistently beside
// the full-color ✅ ❌ 🚫. The MR ref is NOT inlined into the completed label — the MR
// now rides the root's context block (mrContextElem) — and the milestone/health flags
// live there too, not glued onto the label. Human stops take precedence over
// the needs-landing label and are classified by runpresentation.HumanStopReason.
func statusGlyph(rc store.GetSlackRunContextRow) (emoji, label string) {
	return statusGlyphOf(glyphFactsOfRow(rc))
}

// glyphFacts is the part of a run's state the status glyph and the hold predicates read. The
// notifier fills it from its run-context row (glyphFactsOfRow) and the App Home from the API's run
// DTO (glyphFactsOfDTO), so every surface names a state through the one switch in statusGlyphOf.
// A NULL or absent enum is "".
type glyphFacts struct {
	Status string
	// StopKind is runs.stop_kind, the signal HumanStopReason classifies.
	StopKind string
	// HoldReason, RecoveryWaitCause and RateLimitType are the park enums.
	HoldReason, RecoveryWaitCause, RateLimitType string
	// LandingState is the derived landing bucket of a failed run (workersvc.DeriveLandingState).
	LandingState string
}

func (f glyphFacts) iterationHold() bool {
	return f.Status == "paused" && f.HoldReason == "iteration_budget_exhausted"
}

func (f glyphFacts) providerHold() bool {
	return f.Status == "paused" && f.HoldReason == "provider_unavailable"
}

func (f glyphFacts) weeklyReserveHold() bool {
	return f.Status == "paused" && f.HoldReason == "weekly_reserve"
}

func (f glyphFacts) spendLimitHold() bool {
	return f.Status == "recovery_wait" && f.RecoveryWaitCause == spendLimitCause
}

func (f glyphFacts) providerGatewayPark() bool {
	return f.RateLimitType == workersvc.RateLimitTypeProviderGatewayLimit
}

// glyphFactsOfRow reads the facts off the notifier's run-context row.
func glyphFactsOfRow(rc store.GetSlackRunContextRow) glyphFacts {
	return glyphFacts{
		Status:            rc.Status,
		StopKind:          pgStr(rc.StopKind),
		HoldReason:        pgStr(rc.HoldReason),
		RecoveryWaitCause: pgStr(rc.RecoveryWaitCause),
		RateLimitType:     pgStr(rc.RateLimitType),
		LandingState:      slackLandingState(rc),
	}
}

// pgStr is a nullable text column's value, "" when NULL.
func pgStr(t pgtype.Text) string {
	if t.Valid {
		return t.String
	}
	return ""
}

// statusGlyphOf is statusGlyph over glyphFacts.
func statusGlyphOf(f glyphFacts) (emoji, label string) {
	switch runpresentation.HumanStopReason(f.Status, f.StopKind) {
	case "cancelled":
		return "🚫", "Cancelled"
	case "plan_rejected":
		return "🚫", "Stopped (plan rejected)"
	}
	switch f.Status {
	case "queued":
		return "⏳", "Queued"
	case "claimed", "running":
		return "▶️", "Running"
	case "awaiting_approval":
		return "⏸️", "Needs your approval"
	case "awaiting_input":
		// Without this case the default arm below renders the raw enum `awaiting_input`
		// on the root line of a user-facing DM — the web has a replace(/_/g," ") fallback,
		// Slack has none (PRD #88 M3).
		return "❓", "Needs your answer"
	case "awaiting_followup":
		// PRD #517: an interactive task parked awaiting the user's next follow-up. Distinct
		// emoji and label from awaiting_input's ❓ "Needs your answer" — this is a follow-up
		// park, not a clarification. Without this case the default arm renders the raw enum
		// `awaiting_followup` on the root line (Slack has no _→space fallback).
		return "💬", "Awaiting your follow-up"
	case "limit_wait":
		if f.providerGatewayPark() {
			return "⏸️", "Waiting · provider gateway rate limit"
		}
		return "⏸️", "Paused · usage limit"
	case "paused":
		if f.iterationHold() {
			return "⚠️", "Iteration limit reached"
		}
		if f.providerHold() {
			return "⚠️", "Needs your attention · provider unavailable"
		}
		if f.weeklyReserveHold() {
			return "⏸️", "Paused · weekly usage reserve"
		}
		return "", f.Status
	case "recovery_wait":
		if f.spendLimitHold() {
			return "⚠️", "Needs your attention · API spend limit"
		}
		if f.RecoveryWaitCause == "provider_outage" {
			return "🔄", "Recovering · provider outage"
		}
		// issue #1197: recovery parks include timed retries and owner-held causes (#3509).
		// Without this case the default arm below renders the raw enum `recovery_wait` on
		// the root line of a user-facing DM (Slack has no _→space fallback, PRD #88 M3
		// added the explicit awaiting_input/awaiting_followup cases for exactly this bug).
		// A distinct 🔄 glyph and "Recovering" label, not limit_wait's ⏸️ pause, because
		// this is not a usage limit.
		return "🔄", "Recovering"
	case "completed":
		return "✅", "Completed"
	case "failed":
		// issue #1418: name the "needs landing" bucket on the root/DM status line when the
		// failed run's committed work is human-landable; keep the ❌ glyph. unrecoverable/none
		// read as plain "Failed", exactly as before.
		if f.LandingState == workersvc.LandingStateNeedsLanding {
			return "❌", "Failed — needs landing"
		}
		return "❌", "Failed"
	default:
		// An unknown enum keeps its raw string with no glyph, mirroring the old default
		// arm — a byte-honest degrade rather than a fabricated emoji.
		return "", f.Status
	}
}

// mrLink is the forge merge/pull-request URL for the completed-run thread line. It
// prefers the forge-supplied mr_web_url the worker persisted at MR creation (PRD
// #65 D8) — the only correct link on Forgejo, whose `/{owner}/{repo}/pulls/N`
// grammar the GitLab reconstruction below never knew. That value is WORKER-supplied
// and stored without scheme validation, so it is https-guarded here exactly like
// the web's isHttpsUrl before it becomes a rendered link. Rows created before
// mr_web_url landed (all GitLab — the forgejo gate flips last) fall back to
// reconstructing the GitLab URL from the repo web url. The chosen URL is
// mrkdwn-escaped either way (a normal URL has no & < >, so this is a no-op for legit
// links and only neutralizes a hostile one).
func mrLink(rc store.GetSlackRunContextRow) string {
	if u := persistedMRLink(rc); u != "" {
		return u
	}
	if !rc.MrIid.Valid || rc.WebUrl == "" {
		return ""
	}
	return fmt.Sprintf("%s/-/merge_requests/%d", EscapeMrkdwn(strings.TrimRight(rc.WebUrl, "/")), rc.MrIid.Int64)
}

// persistedMRLink is mrLink's first branch alone: the persisted, https-guarded
// mr_web_url, or "". Issue #3813 uses it as the proof of publication, which the GitLab
// reconstruction from mr_iid is not.
func persistedMRLink(rc store.GetSlackRunContextRow) string {
	if rc.MrWebUrl.Valid && isHTTPSURL(rc.MrWebUrl.String) {
		return EscapeMrkdwn(rc.MrWebUrl.String)
	}
	return ""
}

// isHTTPSURL guards a worker-supplied URL before it becomes a rendered link — the
// Go twin of the web's isHttpsUrl (api.ts). https-only, so a hostile http:/
// javascript: mr_web_url is never surfaced.
func isHTTPSURL(u string) bool {
	return strings.HasPrefix(u, "https://")
}

// forgeMrAbbrev / forgeMrRef are the Go twins of web/src/lib/forgeNoun.ts (PRD #65
// D2, #238 D2), kept adjacent-in-review with the SAME mapping so a Forgejo/GitHub
// run's DM reads in its own vocabulary: "PR #N" rather than GitLab's "MR !N". Both
// PR-forges (Forgejo AND GitHub) are named explicitly — a missing github arm would
// silently render "MR !N" for a GitHub card (the D2 trap). Any unknown/absent
// forge_type is GitLab's form.
func forgeMrAbbrev(forgeType string) string {
	if forgeType == "forgejo" || forgeType == "github" {
		return "PR"
	}
	return "MR"
}

func forgeMrRef(forgeType string) string {
	// Forgejo "#N" for a pull request; GitHub "#N" (its PRs and issues share one
	// number namespace, so "#42" is correct). GitLab writes "!N".
	if forgeType == "forgejo" || forgeType == "github" {
		return "#"
	}
	return "!"
}

func iid(v pgtype.Int8) int64 {
	if v.Valid {
		return v.Int64
	}
	return 0
}

func iterationHold(rc store.GetSlackRunContextRow) bool {
	return glyphFactsOfRow(rc).iterationHold()
}

// iterationStateDetail uses the frozen wall budget only when every input is known.
// A NULL wall budget depends on global configuration unavailable to the notifier.
func iterationStateDetail(rc store.GetSlackRunContextRow) string {
	if !iterationHold(rc) {
		return ""
	}
	detail := "Paused; Resume to request another iteration allowance, or Cancel from the run page. " +
		"CLI: `uzi run resume " + rc.ID.String() + "` or `uzi run cancel " + rc.ID.String() + "`."
	if rc.BudgetWallSeconds.Valid && rc.BudgetWallSeconds.Int32 > 0 && rc.StartedAt.Valid && rc.StatusSince.Valid {
		used := max(0, int64(rc.StatusSince.Time.Sub(rc.StartedAt.Time).Seconds())-int64(rc.BudgetPausedSeconds))
		total := int64(rc.BudgetWallSeconds.Int32) + int64(rc.BudgetExtensionSeconds) + int64(rc.BudgetFinalizeSeconds)
		if used >= total {
			detail += " Wall time exhausted; add time with `uzi run extend " + rc.ID.String() + " --by 2h`. Extend adds time only; then Resume."
		}
	}
	return detail
}

// qcardMemo is the last state a question card was edited to (or posted in). An open card's
// state carries the digest of the payload it renders (openState), so a same-id re-park whose
// questions or options changed re-renders the card instead of leaving stale buttons that
// verify() would refuse.
type qcardMemo struct{ ts, state string }

// openState is the memo state of an open card rendering q.
func openState(q runquestion.Payload) string {
	return "open:" + runquestion.Digest(q)
}

func (n *Notifier) rememberQuestionCard(runID uuid.UUID, ts, state string) {
	if n.qcards == nil {
		n.qcards = make(map[uuid.UUID]qcardMemo)
	}
	n.qcards[runID] = qcardMemo{ts: ts, state: state}
}

func submittedState(r store.AnswerSubmissionReceipt) string {
	return "submitted:" + r.AnswerLabel.String
}

// syncQuestionCard edits the run's recorded question card to what the database says, in
// priority order: closed (the run is not awaiting input, or its open question is not the
// card's), then submitted (a receipt exists for the card's question), else open. It reads the
// anchor's card, never a caller's belief, and echoes only a receipt's option label, never free
// text. openQID is the run's open question id ("" when unknown or not awaiting input). The edit
// goes through the delivery verifier at decision priority, only while the anchor still names this
// question card (editQuestion).
//
// It returns the state the card is known to show afterwards: the memo's state when the memo already
// shows it, the state it just edited the card to, or "" when the card's state is unknown (no card,
// a read failure, or an edit that did not reach Slack).
func (n *Notifier) syncQuestionCard(ctx context.Context, runID, ownerID uuid.UUID, anchor store.SlackRunMessage, status, openQID string) string {
	ts := strings.TrimSpace(anchor.QuestionTs.String)
	if !anchor.QuestionID.Valid || anchor.QuestionID.String == "" || ts == "" {
		return ""
	}
	memo, known := n.qcards[runID]
	known = known && memo.ts == ts

	var (
		state, fallback string
		blocks          []slack.Block
	)
	if status != "awaiting_input" || openQID != anchor.QuestionID.String {
		blocks, fallback = questionStateBlocks(true, "")
		state = "closed"
	} else {
		receipt, err := n.store.GetAnswerSubmissionReceipt(ctx, store.GetAnswerSubmissionReceiptParams{RunID: runID, QuestionID: anchor.QuestionID.String})
		switch {
		case err == nil:
			blocks, fallback = questionStateBlocks(false, receipt.AnswerLabel.String)
			state = submittedState(receipt)
		case errors.Is(err, pgx.ErrNoRows):
			// Open and unanswered. A card this process last edited to open for the same payload
			// is already right (the memo check below). Anything else (a requeue closed it, a
			// restart emptied the memo, or a same-id re-park changed the payload) is rendered
			// open again: one idempotent chat.update.
			var ok bool
			if blocks, state, ok = n.openQuestionBlocks(ctx, runID, anchor.QuestionID.String, anchor.QuestionDigest); !ok {
				return ""
			}
			fallback = "The run needs your answer"
		default:
			n.logf("question card receipt", err)
			return ""
		}
	}
	if known && memo.state == state {
		return state
	}
	res := editVerified(ctx, n.verifier, n.store, n.poster, editOp{
		Kind: editQuestion, RunID: runID, OwnerID: ownerID, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs,
		TS: ts, QuestionID: anchor.QuestionID.String, Fallback: fallback, Blocks: blocks,
	})
	if res.Outcome != editDelivered {
		if res.Err != nil {
			n.logf("edit question card", res.Err)
		}
		return ""
	}
	n.rememberQuestionCard(runID, ts, state)
	return state
}

// openQuestionBlocks re-renders the open card for questionID from the stored payload and
// returns the card's memo state (openState). It renders only when the anchor's recorded digest is
// a hex digest equal to the latest payload's: a card is never re-rendered in place for a changed
// payload (handleQuestion retires it and posts a new one), and a payload-less card (the no-payload
// sentinel) or a legacy row has nothing to restore.
func (n *Notifier) openQuestionBlocks(ctx context.Context, runID uuid.UUID, questionID string, anchorDigest pgtype.Text) ([]slack.Block, string, bool) {
	raw, err := n.store.GetLatestRunQuestion(ctx, runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("load question", err)
		}
		return nil, "", false
	}
	q, ok := runquestion.Parse(raw)
	if !ok || q.QuestionID != questionID {
		return nil, "", false
	}
	if !anchorDigest.Valid || anchorDigest.String == "" || anchorDigest.String == runquestion.NoPayloadDigest ||
		anchorDigest.String != runquestion.Digest(q) {
		return nil, "", false
	}
	base, _ := n.baseURL(ctx)
	return questionThreadBlocks(runID, q, base), openState(q), true
}

// handleQuestionCardUpdate is PublishQuestionCard's drain-side handler: an answer was just
// accepted by a surface that is not the card itself (a button, the modal or a thread reply), or
// a press found the question already answered. It re-reads the run and the anchor and syncs the
// card, so the card shows "Answer submitted" (and the option label of a button press).
//
// The request's notice slot is resolved on every way out: delivered when the card (the request's
// own message, or after a relink the replacement card of the same question) is known to show
// submitted or closed, not delivered otherwise, so the person is told another way.
func (n *Notifier) handleQuestionCardUpdate(ctx context.Context, req QuestionCardRequest) {
	delivered := false
	defer func() { req.Slot.resolve(delivered) }()
	runID := req.RunID
	anchor, err := n.store.GetSlackRunMessage(ctx, runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("question card anchor", err)
		}
		return
	}
	run, err := n.store.GetRunByID(ctx, runID)
	if err != nil {
		n.logf("question card run", err)
		return
	}
	state := n.syncQuestionCard(ctx, runID, run.UserID, anchor, run.Status, run.OpenQuestionID.String)
	delivered = req.QuestionID != "" && anchor.QuestionID.Valid && anchor.QuestionID.String == req.QuestionID &&
		(state == "closed" || strings.HasPrefix(state, "submitted:"))
}
