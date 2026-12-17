package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The quiet-hours flush and the decision retry (PRD #4850 modules 4, 6 and 7), run on the notifier's
// drain for one owner per event.
//
// A flush event, once the owner's window is over, does at most one of two things. First the owner's
// pending decisions, each exactly once per flush: a decision that is stale is retired, one already on
// a live anchor is marked anchored, and any other is re-posted through the existing handleGate /
// handleQuestion path (the pacer carried in the context counts and spaces its messages). After a
// decision was attempted the owner is offered again, so the next decision, or the summary, is
// another event interleaved with the rest of the drain. When every pending decision has had its
// attempt (a success, a failure or a retirement) the summary follows and never waits for a failed
// decision: it lists it as "waiting, posting failed" while the retry pass keeps trying.
//
// The summary is one claim: readiness, claim (which owns the rows), revalidation, render, started,
// one post, finish. The claim and its rows are committed before the Slack call, so a crash leaves a
// state recovery resolves exactly (scheduled.go recoverClaims); an ambiguous result is never sent
// again.
//
// A pending gate of a self_improve run is the one decision with no card and no anchor: its attempt
// posts a standalone DM instead (attemptSelfImproveGate in selfimprove_gate.go).

// handleFlush is a flush event on the drain.
func (n *Notifier) handleFlush(ctx context.Context, ev schedEvent) {
	s := n.sched
	channel, slackID, verdict := n.verifier.VerifiedDM(ctx, ev.owner)
	if verdict != VerdictMatch {
		return // undeliverable or unproven: the next tick selects the owner again
	}
	view := n.viewFor(ctx, ev.owner)
	if in, _ := view().quiet.inWindow(n.now()); in {
		return // a newer window opened: the rows wait for it to end
	}

	// (a) decisions first, each once per flush.
	decs, err := s.st.ListSlackSummaryDecisions(ctx, store.ListSlackSummaryDecisionsParams{
		UserID: ev.owner, SlotEnd: pgtype.Timestamptz{Time: ev.slotEnd, Valid: true},
	})
	if err != nil {
		n.logf("list deferred decisions", err)
		return
	}
	for _, d := range decs {
		if !flushOwes(d, ev.slotEnd) {
			continue
		}
		res := n.attemptDecision(ctx, decisionRef{id: d.ID, user: d.UserID, run: d.RunID, key: d.ItemKey}, channel, view)
		switch res.kind {
		case attemptSettled:
			continue
		case attemptPosted:
			s.offer(ev)
		case attemptRefused:
			s.offerAt(ev, res.at)
		}
		return
	}

	n.flushSummary(ctx, ev, channel, slackID)
}

// flushOwes reports whether a decision row is owed its attempt of the flush whose slot ends at
// slotEnd: pending, and not attempted since that slot.
func flushOwes(d store.SlackDeferredItem, slotEnd time.Time) bool {
	return d.DecisionState.Valid && d.DecisionState.String == "pending" &&
		(!d.AttemptedAt.Valid || d.AttemptedAt.Time.Before(slotEnd))
}

// handleDecisionRetry is a retry event on the drain: the owner's pending decisions that are past
// their failure backoff, one attempt per event (the owner is offered again with the rest), through
// the same steps as the flush's. It is independent of the summary slot: a decision whose flush
// attempt is still owed is left to that flush.
func (n *Notifier) handleDecisionRetry(ctx context.Context, ev schedEvent) {
	s := n.sched
	channel, _, verdict := n.verifier.VerifiedDM(ctx, ev.owner)
	switch verdict {
	case VerdictMatch:
	case VerdictUnknown:
		// The DM could not be opened: a failed delivery attempt, which spaces the next one.
		ids := make([]uuid.UUID, 0, len(ev.rows))
		for _, r := range ev.rows {
			ids = append(ids, r.ID)
		}
		if _, err := s.st.RecordSlackDeferredFailure(ctx, ids); err != nil {
			n.logf("record deferred decision failure", err)
		}
		return
	default:
		return
	}
	view := n.viewFor(ctx, ev.owner)
	in, _ := view().quiet.inWindow(n.now())
	if in && view().quiet.decisions {
		return // decisions wait for the window to end
	}
	for i, r := range ev.rows {
		if !in && retryOwesFlush(r) {
			continue // the flush that is due attempts it first
		}
		res := n.attemptDecision(ctx, decisionRef{id: r.ID, user: r.UserID, run: r.RunID, key: r.ItemKey, retry: true}, channel, view)
		switch res.kind {
		case attemptSettled:
			continue
		case attemptPosted:
			if rest := ev.rows[i+1:]; len(rest) > 0 {
				ev.rows = rest
				s.offer(ev)
			}
		}
		return
	}
}

// retryOwesFlush reports whether the retry pass should leave a row to the owner's flush: a flush is
// due and claimable now (flush_slot_end), its slot covers the row (the flush lists decisions whose
// window ended by the slot end, a NULL window included), and that flush still owes the row its
// attempt (flushOwes' cutoff). Otherwise no flush will attempt it soon, so the retry pass posts it:
// the owner left the window early, a newer row's later window holds the slot open, or the slot is
// already final.
func retryOwesFlush(r store.ClaimPendingSlackDecisionsRow) bool {
	if !r.FlushSlotEnd.Valid {
		return false
	}
	slotEnd := r.FlushSlotEnd.Time
	if r.WindowEnd.Valid && r.WindowEnd.Time.After(slotEnd) {
		return false
	}
	return !r.AttemptedAt.Valid || r.AttemptedAt.Time.Before(slotEnd)
}

// decisionRef names one pending decision row.
type decisionRef struct {
	id, user uuid.UUID
	run      pgtype.UUID
	key      string
	retry    bool // the retry pass's attempt: honours a failure backoff recorded since its selection
}

func (d decisionRef) isGate() bool { return strings.HasPrefix(d.key, "gate:") }

type attemptKind int

const (
	// attemptSettled: the row was retired or anchored with no post; carry on with the next one.
	attemptSettled attemptKind = iota
	// attemptPosted: a re-post was attempted (or handed to the card writer); offer the owner again.
	attemptPosted
	// attemptRefused: nothing was posted, the pacer or readiness said wait until at.
	attemptRefused
	// attemptStop: a store error ended the attempt; the next tick selects it again.
	attemptStop
)

type attemptResult struct {
	kind attemptKind
	at   time.Time
}

// awaitingDecision reports whether the run still awaits exactly the decision key names: a gate at the
// same gate_revision, or the question whose id is the run's open_question_id.
func awaitingDecision(run store.Run, key string) bool {
	switch {
	case run.Status == "awaiting_approval":
		return key == keyGate(run.ID, run.GateRevision)
	case run.Status == "awaiting_input" && run.OpenQuestionID.Valid && run.OpenQuestionID.String != "":
		return key == keyQuestion(run.ID, run.OpenQuestionID.String)
	}
	return false
}

// anchorShowsDecision reports whether the run's live anchor already carries the decision's card: not
// invalidated, with the gate card at the run's revision or the question card of its open question.
func anchorShowsDecision(a store.SlackRunMessage, run store.Run, key string) bool {
	if a.DeliveryInvalidatedAt.Valid {
		return false
	}
	if strings.HasPrefix(key, "gate:") {
		return a.GateTs.Valid && a.GateTs.String != "" && a.GateRevision.Valid && a.GateRevision.Int64 == run.GateRevision
	}
	return a.QuestionTs.Valid && a.QuestionTs.String != "" && a.QuestionID.Valid && a.QuestionID.String == run.OpenQuestionID.String
}

// markDecisionAnchored consumes the pending row of a decision whose card the live anchor shows.
func (n *Notifier) markDecisionAnchored(ctx context.Context, d decisionRef, run store.Run) error {
	arg := store.MarkSlackDecisionAnchoredParams{UserID: d.user, ItemKey: d.key, RunID: run.ID}
	if d.isGate() {
		arg.GateRevision = pgtype.Int8{Int64: run.GateRevision, Valid: true}
	} else {
		arg.QuestionID = pgconv.Text(run.OpenQuestionID.String)
	}
	_, err := n.sched.st.MarkSlackDecisionAnchored(ctx, arg)
	return err
}

// attemptDecision gives one pending decision its attempt: revalidate it by identity through the run,
// retire it when stale, mark it anchored when a live anchor already shows it, and otherwise re-post
// it through handleGate / handleQuestion under the call-time pacer at decision priority. A
// self_improve run's gate has no anchor and no card: it takes attemptSelfImproveGate
// (selfimprove_gate.go) before the anchor is read, and a delivered DM settles the row as stale.
//
// A refused attempt (readiness says wait, or the pacer made no request) records no failure and
// gives the attempt stamp back, so it is not this flush's attempt. A failure is recorded
// (RecordSlackDeferredFailure) only when a post was tried and failed (ScheduledPostFailed); an
// attempt that made no post for another reason records none, and neither does a hand-off to the
// card writer, which has no anchor to post under or whose owner moved to another DM (it counts as
// the attempt).
func (n *Notifier) attemptDecision(ctx context.Context, d decisionRef, channel string, view viewFn) attemptResult {
	s := n.sched
	stop := attemptResult{kind: attemptStop}
	settled := attemptResult{kind: attemptSettled}
	retire := func() attemptResult {
		if _, err := s.st.MarkSlackDecisionStale(ctx, store.MarkSlackDecisionStaleParams{ID: d.id, UserID: d.user}); err != nil {
			n.logf("retire deferred decision", err)
			return stop
		}
		return settled
	}

	if !d.run.Valid {
		return retire() // the run was deleted
	}
	runID := uuid.UUID(d.run.Bytes)
	run, err := n.store.GetRunByID(ctx, runID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return retire()
	case err != nil:
		n.logf("load run (deferred decision)", err)
		return stop
	}
	if !awaitingDecision(run, d.key) {
		return retire()
	}
	if run.Kind == runkind.SelfImprove && d.isGate() {
		return n.attemptSelfImproveGate(ctx, d, runID, channel, view)
	}
	anchor, aerr := n.store.GetSlackRunMessage(ctx, runID)
	haveAnchor := aerr == nil
	if aerr != nil && !errors.Is(aerr, pgx.ErrNoRows) {
		n.logf("load anchor (deferred decision)", aerr)
		return stop
	}
	if haveAnchor && anchorShowsDecision(anchor, run, d.key) {
		if err := n.markDecisionAnchored(ctx, d, run); err != nil {
			n.logf("mark deferred decision anchored", err)
			return stop
		}
		return settled
	}
	rc, err := n.store.GetSlackRunContext(ctx, runID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return retire() // no repo: the run has no Slack card
	case err != nil:
		n.logf("load run context (deferred decision)", err)
		return stop
	}

	need := 1
	if d.isGate() {
		need = 2 // the plan and its card
		if !n.cardActive() {
			need = 3 // a full pass may also post the root
		}
	}
	if ready, at := s.sp.ScheduledReady(channel, PriorityDecision, need); !ready {
		return attemptResult{kind: attemptRefused, at: at}
	}
	stamp, err := s.st.SetSlackDecisionAttempted(ctx, store.SetSlackDecisionAttemptedParams{ID: d.id, UserID: d.user, Retry: d.retry})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// No longer pending (another path anchored or retired it) or, for a retry, a failure since
		// its selection put it back in backoff: the retry pass selects it again once that ends.
		return settled
	case err != nil:
		n.logf("stamp deferred decision attempt", err)
		return stop
	}

	pctx := WithSlackPriority(WithScheduledPacing(ctx), PriorityDecision)
	st := stepOK
	if !haveAnchor && n.cardActive() {
		// No root to post under: the card writer creates it and its reconcile re-posts the decision
		// on today's path. The hand-off is the attempt; no failure is recorded.
		n.markCard(runID, PriorityDecision)
		return attemptResult{kind: attemptPosted}
	}
	base, _ := n.baseURL(ctx)
	if !haveAnchor {
		n.handle(pctx, stateEvent{runID: runID, status: rc.Status}) // legacy mode: a full pass posts the root too
	} else {
		render := func() (string, []slack.Block) {
			blocks, fallback := rootBlocks(rc, base)
			return fallback, blocks
		}
		for pass := 0; pass < maxAnchorPasses; pass++ {
			if d.isGate() {
				st = n.handleGate(pctx, rc, &anchor, render, base, view)
			} else {
				st = n.handleQuestion(pctx, rc, &anchor, render, base, view)
			}
			if st != stepMoved {
				break
			}
		}
	}

	// What the attempt did, read from the state it left.
	if ScheduledPaceRefused(pctx) {
		if _, err := s.st.RestoreSlackDecisionAttempted(ctx, store.RestoreSlackDecisionAttemptedParams{
			Previous: stamp.PreviousAttemptedAt, ID: d.id, UserID: d.user, Stamped: stamp.AttemptedAt,
		}); err != nil {
			n.logf("restore deferred decision attempt", err)
		}
		at := n.now().Add(scheduledChannelGap)
		if ready, readyAt := s.sp.ScheduledReady(channel, PriorityDecision, need); !ready && readyAt.After(at) {
			at = readyAt
		}
		return attemptResult{kind: attemptRefused, at: at}
	}
	if fresh, err := n.store.GetSlackRunMessage(ctx, runID); err == nil && anchorShowsDecision(fresh, run, d.key) {
		if err := n.markDecisionAnchored(ctx, d, run); err != nil {
			n.logf("mark deferred decision anchored", err)
		}
		return attemptResult{kind: attemptPosted}
	}
	if st == stepStop {
		// The verifier or an anchor write refused it (no verified DM, a lost race, a hand-off to the
		// card writer): nothing was posted that failed.
		return attemptResult{kind: attemptPosted}
	}
	if again, err := n.store.GetRunByID(ctx, runID); err == nil && !awaitingDecision(again, d.key) {
		retire() // the run moved on while the attempt was in flight
		return attemptResult{kind: attemptPosted}
	}
	if v := view(); v.quiet.decisions {
		if in, _ := v.quiet.inWindow(n.now()); in {
			return attemptResult{kind: attemptPosted} // a window opened again: the policy deferred it
		}
	}
	if !ScheduledPostFailed(pctx) {
		// No post was tried and failed (a plan count that could not be read, a plan not yet saved, a
		// question card not yet durable): the row stays pending with no failure recorded, so its
		// summary line reads "waiting" rather than "waiting, posting failed".
		return attemptResult{kind: attemptPosted}
	}
	if _, err := s.st.RecordSlackDeferredFailure(ctx, []uuid.UUID{d.id}); err != nil {
		n.logf("record deferred decision failure", err)
	}
	return attemptResult{kind: attemptPosted}
}

// flushSummary is steps (b) to (f) of a flush event: one summary DM through the claim machinery.
func (n *Notifier) flushSummary(ctx context.Context, ev schedEvent, channel, slackID string) {
	s := n.sched
	qs := s.st

	// (b) readiness, recording nothing: not ready means no claim and no attempt burned.
	if ready, at := s.sp.ScheduledReady(channel, PriorityTelemetry, 1); !ready {
		s.offerAt(ev, at)
		return
	}
	// (c) claim; not eligible owns nothing.
	claim, err := qs.ClaimAndOwnSlackSend(ctx, store.ClaimAndOwnSlackSendParams{
		UserID: ev.owner, Kind: kindQuietFlush, Slot: ev.slot, Boot: s.boot,
		SlotEnd: pgtype.Timestamptz{Time: ev.slotEnd, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		n.logf("claim quiet flush", err)
		return
	}
	id := claim.ClaimID
	failBeforeCall := func(what string, err error) {
		n.logf(what, err)
		s.finish(ctx, "failed before call", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendFailedBeforeCall(c, store.FinishSlackSendFailedBeforeCallParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
	}

	// (d) read the rows still owned and revalidate every line.
	items, err := qs.ListSlackOwnedItems(ctx, id)
	if err != nil {
		failBeforeCall("read owned deferred items", err)
		return
	}
	sum, err := n.buildSummary(ctx, ev, items)
	if err != nil {
		failBeforeCall("build the quiet-hours summary", err)
		return
	}
	if sum.empty {
		s.finish(ctx, "skipped empty", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendSkipped(c, store.FinishSlackSendSkippedParams{State: "skipped_empty", ID: id, Boot: s.boot})
			return r.Fenced, e
		})
		return
	}

	// (e) wait out the channel's not-before so the in-poster wait is normally zero, commit to sending
	// (this boot's claim only), then post through the verifier to exactly the DM resolved above.
	if nb := s.sp.ScheduledNotBefore(channel); !nb.IsZero() {
		if d := nb.Sub(n.now()); d > 0 {
			if err := s.sleep(ctx, min(d, scheduledMaxWait)); err != nil {
				failBeforeCall("wait for the channel", err)
				return
			}
		}
	}
	// handleFlush checked the window before the claim; a newer one may have opened (or the owner
	// changed their hours) during the claim, the render and the wait. Re-read and give the attempt back
	// unsent: the rows wait for that window to end.
	if in, _ := n.viewFor(ctx, ev.owner)().quiet.inWindow(n.now()); in {
		s.finish(ctx, "released unsent (quiet window opened)", func(c context.Context) (int32, error) {
			r, e := qs.ReleaseSlackSendUnsent(c, store.ReleaseSlackSendUnsentParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
		return
	}
	if sum.overflow > 0 && sum.overflowID == uuid.Nil {
		// A count with no counter row to subtract it from would be reported again by every send.
		failBeforeCall("mark the quiet-hours summary started", errors.New("overflow count without its counter row"))
		return
	}
	started, err := qs.MarkSlackSendStarted(ctx, store.MarkSlackSendStartedParams{
		ID: id, Boot: s.boot, ListedDecisions: sum.listed, OverflowReported: sum.overflow,
		OverflowItemID: pgtype.UUID{Bytes: sum.overflowID, Valid: sum.overflowID != uuid.Nil},
	})
	if err != nil {
		// The start may have committed with its answer lost; no Slack request was made either way. A
		// still-claimed slot fails before the call as usual; a slot a successful finish reports as not
		// claimed (0 rows) is released unsent under this boot. A release that commits before recovery
		// reaches the slot keeps recovery from reading it as an ambiguous send and consuming its notices;
		// if the release fails on every try, or recovery resolved the slot first, recovery's outcome
		// stands. If every finish try errors, nothing more is tried: recovery resolves the slot as before.
		n.logf("mark the quiet-hours summary started", err)
		fenced := int32(-1)
		s.finish(ctx, "failed before call", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendFailedBeforeCall(c, store.FinishSlackSendFailedBeforeCallParams{ID: id, Boot: s.boot})
			if e == nil {
				fenced = r.Fenced
			}
			return r.Fenced, e
		})
		if fenced == 0 {
			s.finish(ctx, "released unsent (start answer lost)", func(c context.Context) (int32, error) {
				r, e := qs.ReleaseSlackSendUnsent(c, store.ReleaseSlackSendUnsentParams{ID: id, Boot: s.boot})
				return r.Fenced, e
			})
		}
		return
	}
	if started == 0 {
		n.logger.Warn("slack notifier: the quiet-hours claim moved before its send; nothing was posted", "claim", id.String())
		return
	}
	blocks, fallback := summaryBlocks(sum)
	n.sendAndFinish(ctx, startedSend{
		owner: ev.owner, channel: channel, slackID: slackID, claim: id, fallback: fallback, blocks: blocks,
		what:    "the quiet-hours summary",
		reoffer: func(at time.Time) { s.offerAt(ev, at) },
	})
}

// startedSend is a scheduled message whose claim has been marked started: where it goes and what
// the claim finish needs to hear. The quiet-hours flush and the daily digest share the post and the
// finish that follows it (sendAndFinish).
type startedSend struct {
	owner            uuid.UUID
	channel, slackID string
	claim            uuid.UUID
	fallback         string
	blocks           []slack.Block
	// what names the message in the log ("the quiet-hours summary", "the daily digest").
	what string
	// reoffer re-enqueues the owner's event at the instant the pacer is next ready, after a refusal
	// that made no request.
	reoffer func(at time.Time)
}

// sendAndFinish posts a started claim's message once and finishes the claim by the outcome (step (f)
// of a flush), detached from ctx and retried in process: a destination that changed makes no request
// and is a definite failure; a post is posted; a pacer refusal gives the attempt back and re-offers
// the owner; a definite failure releases the owned rows; anything else may have been accepted and is
// never sent again.
func (n *Notifier) sendAndFinish(ctx context.Context, m startedSend) {
	s := n.sched
	qs := s.st
	id := m.claim
	pctx := WithSlackPriority(ctx, PriorityTelemetry)
	res := n.postSummary(pctx, m.owner, m.channel, m.slackID, m.fallback, m.blocks)

	switch {
	case res.Verdict != VerdictMatch:
		// The destination changed (or could not be proven): no request was made.
		s.finish(ctx, "failed definite (destination)", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendFailedDefinite(c, store.FinishSlackSendFailedDefiniteParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
	case res.Err == nil:
		s.finish(ctx, "posted", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendPosted(c, store.FinishSlackSendPostedParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
	case errors.Is(res.Err, ErrScheduledPaceRefused):
		// The pacer refused before any request: the attempt is given back, the rows released.
		s.finish(ctx, "released unsent", func(c context.Context) (int32, error) {
			r, e := qs.ReleaseSlackSendUnsent(c, store.ReleaseSlackSendUnsentParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
		n.logf("post "+m.what+" (refused by the pacer)", res.Err)
		if ready, at := s.sp.ScheduledReady(m.channel, PriorityTelemetry, 1); !ready {
			m.reoffer(at)
		}
	case IsDefiniteSendFailure(res.Err):
		n.logf("post "+m.what+" (definite failure)", res.Err)
		s.finish(ctx, "failed definite", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendFailedDefinite(c, store.FinishSlackSendFailedDefiniteParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
	default:
		// Slack may have accepted it: never sent again, the owned rows are consumed.
		n.logf("post "+m.what+" (outcome unknown)", res.Err)
		s.finish(ctx, "ambiguous", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendAmbiguous(c, store.FinishSlackSendAmbiguousParams{ID: id, Boot: s.boot})
			return r.Fenced, e
		})
	}
}

// postSummary posts the summary to the verified DM channel resolved for the event, through the
// verifier, which makes no call when the owner's DM is no longer that one. The poster is asserted
// inline so the sites guard sees the call.
func (n *Notifier) postSummary(ctx context.Context, owner uuid.UUID, channel, slackID, fallback string, blocks []slack.Block) SendResult {
	return n.verifier.sendRun(ctx, owner, ToDM(channel, slackID), func(ch string) error {
		_, err := n.poster.(ScheduledPoster).PostScheduled(ctx, ch, fallback, blocks)
		return err
	})
}

// --- the summary: revalidation and rendering

const (
	// summaryMaxLines is the most lines one summary lists; the rest is counted in "N more in uzi".
	summaryMaxLines = 20
	// summaryRepoRunes and summaryTitleRunes bound the untrusted text of a line after it is
	// scrubbed and before it is escaped (summaryText).
	summaryRepoRunes  = 60
	summaryTitleRunes = 80
	// summaryChunkRunes keeps one section block's text under Slack's 3000 character limit.
	summaryChunkRunes = 2500
)

// summary is the rendered content of one quiet-hours DM and what it reports to the claim.
type summary struct {
	lines []string
	// more counts what is not listed: lines past the cap and the rows folded into overflow.
	more int
	// listed are the decision rows the lines carry; overflow is the folded count the message reports.
	listed   []uuid.UUID
	overflow int32
	// overflowID is the counter row the overflow count was read from (uuid.Nil when none): the
	// claim records it, and the finish and recovery subtract the reported count from that row only.
	overflowID uuid.UUID
	// empty is true when nothing survived revalidation (no decision line and no other line).
	empty bool
}

// runCache is the run contexts one summary reads, by run id; a nil entry is a run with none.
type runCache struct {
	n   *Notifier
	ctx context.Context
	m   map[uuid.UUID]*store.GetSlackRunContextRow
}

func (c *runCache) get(id uuid.UUID) (*store.GetSlackRunContextRow, error) {
	if rc, ok := c.m[id]; ok {
		return rc, nil
	}
	rc, err := c.n.store.GetSlackRunContext(c.ctx, id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		c.m[id] = nil
		return nil, nil
	case err != nil:
		return nil, err
	}
	c.m[id] = &rc
	return &rc, nil
}

// decisionLine is one revalidated decision of a summary.
type decisionLine struct {
	id   uuid.UUID
	text string
}

// buildSummary revalidates everything the claim owns and every decision the slot lists, retiring the
// decisions that are stale, and renders what survives. Any store error is returned: the caller
// finishes the claim as failed before the call.
func (n *Notifier) buildSummary(ctx context.Context, ev schedEvent, items []store.ListSlackOwnedItemsRow) (summary, error) {
	qs := n.sched.st
	base, _ := n.baseURL(ctx)
	cache := &runCache{n: n, ctx: ctx, m: map[uuid.UUID]*store.GetSlackRunContextRow{}}

	decs, err := qs.ListSlackSummaryDecisions(ctx, store.ListSlackSummaryDecisionsParams{
		UserID: ev.owner, SlotEnd: pgtype.Timestamptz{Time: ev.slotEnd, Valid: true},
	})
	if err != nil {
		return summary{}, fmt.Errorf("list deferred decisions: %w", err)
	}
	var dlines []decisionLine
	for _, d := range decs {
		text, ok, err := n.decisionSummaryLine(ctx, ev.owner, d, cache, base)
		if err != nil {
			return summary{}, err
		}
		if ok {
			dlines = append(dlines, decisionLine{d.ID, text})
		}
	}

	var survivors []string
	var overflow int32
	var overflowID uuid.UUID
	for _, it := range items {
		if it.Class == "overflow" {
			overflow += it.Folded
			overflowID = it.ID
			continue
		}
		text, ok, err := n.itemSummaryLine(ctx, ev.owner, it, cache, base)
		if err != nil {
			return summary{}, err
		}
		if ok {
			survivors = append(survivors, text)
		}
	}

	sum := summary{overflow: overflow, overflowID: overflowID, empty: len(dlines) == 0 && len(survivors) == 0}
	for _, d := range dlines {
		if len(sum.lines) >= summaryMaxLines {
			sum.more++
			continue
		}
		sum.lines = append(sum.lines, d.text)
		sum.listed = append(sum.listed, d.id)
	}
	for _, text := range survivors {
		if len(sum.lines) >= summaryMaxLines {
			sum.more++
			continue
		}
		sum.lines = append(sum.lines, text)
	}
	sum.more += int(overflow)
	return sum, nil
}

// decisionSummaryLine revalidates one decision by identity and renders its line, or retires it. The
// line never claims a card exists: a decision whose card is not recorded reads "waiting" (and
// "waiting, posting failed" after a post error was seen); one whose card is recorded carries only
// the link.
func (n *Notifier) decisionSummaryLine(ctx context.Context, owner uuid.UUID, d store.SlackDeferredItem, cache *runCache, base string) (string, bool, error) {
	retire := func() (string, bool, error) {
		if _, err := n.sched.st.MarkSlackDecisionStale(ctx, store.MarkSlackDecisionStaleParams{ID: d.ID, UserID: owner}); err != nil {
			return "", false, fmt.Errorf("retire deferred decision: %w", err)
		}
		return "", false, nil
	}
	if !d.RunID.Valid {
		return retire()
	}
	runID := uuid.UUID(d.RunID.Bytes)
	run, err := n.store.GetRunByID(ctx, runID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return retire()
	case err != nil:
		return "", false, fmt.Errorf("load run (deferred decision): %w", err)
	}
	if !awaitingDecision(run, d.ItemKey) {
		return retire()
	}
	rc, err := cache.get(runID)
	if err != nil {
		return "", false, fmt.Errorf("load run context (deferred decision): %w", err)
	}
	if rc == nil {
		return retire()
	}
	label := "Question"
	if strings.HasPrefix(d.ItemKey, "gate:") {
		label = "Plan ready"
	}
	parts := []string{label, runRef(*rc)}
	if link := runLink(base, runID); link != "" {
		parts = append(parts, link)
	}
	if d.DecisionState.String == "pending" {
		if d.LastFailedAt.Valid {
			parts = append(parts, "waiting, posting failed")
		} else {
			parts = append(parts, "waiting")
		}
	}
	return strings.Join(parts, " · "), true, nil
}

// itemSummaryLine revalidates one owned informational row and renders its line, or drops it. A
// terminal, notification or credential-switch row survives; a progress row is dropped once the run
// is terminal (its outcome row supersedes it); a health row survives while the flag holds; an
// attention row only while the run's current hold is the one it was written for (a park of another
// kind has replaced it otherwise); a row of a run that no longer exists is dropped. A
// notification line is its stored render title when the notification still carries one, else a fixed
// label of its kind: never empty and never the payload.
func (n *Notifier) itemSummaryLine(ctx context.Context, owner uuid.UUID, it store.ListSlackOwnedItemsRow, cache *runCache, base string) (string, bool, error) {
	var (
		rc    *store.GetSlackRunContextRow
		runID uuid.UUID
	)
	if it.RunID.Valid {
		runID = uuid.UUID(it.RunID.Bytes)
		var err error
		if rc, err = cache.get(runID); err != nil {
			return "", false, fmt.Errorf("load run context (deferred item): %w", err)
		}
	}
	parts := []string{}
	switch keyPrefix(it.ItemKey) {
	case "notif":
		label := notificationLabel(it.Kind)
		if id, err := uuid.Parse(strings.TrimPrefix(it.ItemKey, "notif:")); err == nil {
			title, err := n.sched.st.GetSlackSummaryNotificationTitle(ctx, store.GetSlackSummaryNotificationTitleParams{ID: id, UserID: owner})
			switch {
			case err == nil:
				if t := summaryText(title, summaryTitleRunes); t != "" {
					label = t
				}
			case !errors.Is(err, pgx.ErrNoRows):
				return "", false, fmt.Errorf("read notification title: %w", err)
			}
		}
		parts = append(parts, label)
	case "terminal":
		if rc == nil {
			return "", false, nil
		}
		parts = append(parts, terminalLabel(it.Kind))
	case "progress":
		if rc == nil || isTerminalStatus(rc.Status) {
			return "", false, nil
		}
		parts = append(parts, progressLabel(it.Kind))
	case "health":
		if rc == nil || isTerminalStatus(rc.Status) || rc.Health != it.Kind {
			return "", false, nil
		}
		parts = append(parts, "Needs a look")
	case "attention":
		if rc == nil || !parkedStatus(rc.Status) || it.Kind != n.parkHoldKind(ctx, *rc) {
			return "", false, nil
		}
		parts = append(parts, attentionLabel(it.Kind))
	case "switch":
		if rc == nil {
			return "", false, nil
		}
		parts = append(parts, "Resumed on another credential")
	default:
		parts = append(parts, "Update")
	}
	if rc != nil {
		parts = append(parts, runRef(*rc))
	}
	if runID != uuid.Nil {
		if link := runLink(base, runID); link != "" {
			parts = append(parts, link)
		}
	}
	return strings.Join(parts, " · "), true, nil
}

// keyPrefix is the part of a deferral key before its first colon.
func keyPrefix(key string) string {
	if i := strings.IndexByte(key, ':'); i >= 0 {
		return key[:i]
	}
	return key
}

// parkedStatus reports whether a run is still parked: the states an attention row was written in.
func parkedStatus(status string) bool {
	switch status {
	case "paused", "limit_wait", "pool_wait", "recovery_wait":
		return true
	}
	return false
}

// parkHoldKind is the kind an attention row written for rc's current hold carries (threadDeferItem):
// the publication park kind while the run is parked on one, else its status. A row of another kind
// belongs to a hold that has ended.
func (n *Notifier) parkHoldKind(ctx context.Context, rc store.GetSlackRunContextRow) string {
	if pp := n.publicationParkOf(ctx, rc); pp != nil {
		return pp.kind()
	}
	return rc.Status
}

func terminalLabel(kind string) string {
	switch kind {
	case "completed":
		return "Completed"
	case "failed":
		return "Failed"
	case "cancelled":
		return "Cancelled"
	}
	return "Finished"
}

func progressLabel(kind string) string {
	switch kind {
	case "milestone":
		return "Milestone reached"
	case "resumed":
		return "Resumed"
	case "limit_wait", "pool_wait", parkKindForgePublication:
		return "Paused, will resume on its own"
	}
	return "Progress"
}

func attentionLabel(kind string) string {
	switch kind {
	case "paused":
		return "Paused, needs you"
	case "limit_wait":
		return "Waiting on a usage limit"
	case parkKindForgePublicationHold:
		return "Publishing held"
	}
	return "Needs your attention"
}

// notificationLabel is the fixed label of a notification kind that carries no stored title.
func notificationLabel(kind string) string {
	switch kind {
	case "schedule_error":
		return "Schedule error"
	case "selfimprove_skipped":
		return "Self-improvement skipped"
	case "ci_autofix_halted":
		return "CI autofix halted"
	case "mr_rework_halted":
		return "MR rework halted"
	case "judge_review":
		return "Judge review ready"
	}
	return "Notification"
}

// boundOneLine collapses whitespace (so an untrusted value stays on one line) and bounds s to max
// runes, marking a cut with an ellipsis. It runs before escaping, so an entity is never cut.
func boundOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// summaryText renders one untrusted value of a summary line, in the order gate.go's
// gateCrossCheckReason documents: control and invisible (format) runes are stripped first
// (normalizeModelText, so a credential split with a zero-width space or a BEL is joined again),
// whitespace collapses to one line, the WHOLE text is scrubbed, and only then is it bounded to max
// runes and escaped. Bounding after the scrub means a cut can never leave the head of a credential
// that is below the scrubber's minimum length.
func summaryText(s string, max int) string {
	s = strings.Join(strings.Fields(normalizeModelText(s)), " ")
	return EscapeMrkdwn(boundOneLine(ScrubSecrets(s), max))
}

// runRef is "<repo>#<n> <title>" of a run: bounded, escaped and scrubbed (summaryText), since the
// repository path and the issue title are untrusted.
func runRef(rc store.GetSlackRunContextRow) string {
	ref := fmt.Sprintf("%s#%d", summaryText(rc.PathWithNamespace, summaryRepoRunes), iid(rc.IssueIid))
	if title := summaryText(rc.IssueTitle, summaryTitleRunes); title != "" {
		ref += " " + title
	}
	return ref
}

// summaryBlocks renders the "While you were away" message: a header, the lines in as few section
// blocks as fit Slack's limit, and the count of what is not listed. The fallback text carries no
// untrusted text.
func summaryBlocks(sum summary) ([]slack.Block, string) {
	blocks := []slack.Block{slack.NewHeaderBlock(slack.NewTextBlockObject(slack.PlainTextType, "While you were away", false, false))}
	var chunk strings.Builder
	runes := 0
	flush := func() {
		if chunk.Len() > 0 {
			blocks = append(blocks, threadSectionBlock(chunk.String()))
			chunk.Reset()
			runes = 0
		}
	}
	for _, line := range sum.lines {
		if l := len([]rune(line)) + 1; runes > 0 && runes+l > summaryChunkRunes {
			flush()
		}
		if chunk.Len() > 0 {
			chunk.WriteByte('\n')
		}
		chunk.WriteString(line)
		runes += len([]rune(line)) + 1
	}
	flush()
	fallback := "While you were away"
	if sum.more > 0 {
		more := fmt.Sprintf("%d more in uzi", sum.more)
		blocks = append(blocks, slack.NewContextBlock("slack_quiet_more", threadMrkdwnElem(more)))
		fallback += ": " + more
	}
	return blocks, fallback
}
