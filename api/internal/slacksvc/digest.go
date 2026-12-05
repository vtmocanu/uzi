package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The daily digest at the notifier (PRD #4850 modules 5 to 7, M2). The scheduler SELECTS owners whose
// digest slot (one local date) is due and enqueues one schedDigest event each; the drain handles it
// through the same claim machinery as the quiet-hours summary (flush.go): readiness, claim, reads,
// started, one post, finish. A digest slot is final once posted, ambiguous, skipped (empty or late)
// or failed definite three times, and an ambiguous or posted digest is never sent again.
//
// A digest is sent up to digestLateAfter after its due instant. Later, the slot is claimed only to
// be recorded as skipped_late with its rows released, and the next digest carries them (PRD D9:
// the cutoff is checked immediately before the claim is marked started, so a digest that passed it
// may finish sending after it).

const (
	// digestLateAfter is how long after its due instant a digest may still begin sending.
	digestLateAfter = 3 * time.Hour
	// digestLookback bounds the dates selected: an older date cannot pass the lateness rule anyway.
	digestLookback = 48 * time.Hour
	// digestFirstWindow is the data window of the first digest an owner ever gets (no posted digest
	// to start from).
	digestFirstWindow = 24 * time.Hour
	// digestReadTimeout bounds every read one digest drain makes after its claim (the owned rows, the
	// data source, the finished runs and the schedule fires). A timeout is a read error: the claim
	// finishes failed before the call and the slot is retried.
	digestReadTimeout = time.Minute
	// digestClaimTimeout bounds the digest claim statement, which waits on row locks (claimDigest).
	digestClaimTimeout = 10 * time.Second
	// digestWindowLag is how far both edges of the FINISHED RUNS window sit behind the claim's own
	// claimed_at. A run's finished_at is the start time of the transaction that finished it (now()),
	// which can be long-running: it can be stamped before this claim yet commit after the window's
	// reads ran, so a window that ended at claimed_at would miss it, and the next window (which starts
	// at that claimed_at) would miss it too. Ending every window G behind its claim and starting the
	// next one G behind the previous claim keeps the windows contiguous and leaves a transaction up to
	// G long time to commit before its row is read. The first digest of an owner starts G +
	// digestFirstWindow behind its own claim.
	//
	// The schedule fires window takes no lag (readDigest): fires are read from the single, overwritten
	// run_schedules.last_fire, so a schedule that fires more often than G always has a last_fire newer
	// than claimed_at - G, and a lagged window would leave it out of every digest. A fire's fired_at is
	// stamped by the API just before the write that stores it (one statement for recurring schedules,
	// a short transaction that may wait on the schedule row lock for one-time sweeps), so the commit
	// race the lag closes for runs is short for a fire; without the lag a fire stamped before a claim
	// that commits after its reads can still fall between two windows (and API/database clock skew
	// moves the edge by the skew).
	digestWindowLag = 5 * time.Minute
)

// DigestData is what the daily digest reads besides its own tables: the owner's open decisions and
// their 7-day usage, as the web shows them. ReadAt is the clock reading taken before the reads, so
// the ages rendered from it never overstate how long something has waited.
type DigestData struct {
	// Decisions are the owner's open decisions (a plan gate or a question), oldest wait first, as many
	// as the source returns; MoreDecisions says the source holds more than it returned.
	Decisions     []apitypes.RunListItemDTO
	MoreDecisions bool
	Usage         apitypes.SelfUsageDTO
	ReadAt        time.Time
}

// DigestSource reads DigestData for one uzi user. The application layer implements it (cmd/server's
// slackHomeSource, over the handler's request-free viewer reads) so slacksvc stays out of the
// handler's import graph. An error means no data: the digest of that attempt is not sent.
type DigestSource interface {
	Digest(ctx context.Context, owner uuid.UUID) (DigestData, error)
}

// WithDigestSource wires the digest data source. Without it the scheduler selects no digest (an
// automation notice routed to the digest still waits, then expires after seven days).
func WithDigestSource(src DigestSource) NotifierOption {
	return func(n *Notifier) { n.digestSource = src }
}

// --- selection

// digestCandidate is one owner's oldest eligible digest slot.
type digestCandidate struct {
	owner uuid.UUID
	slot  string
	due   time.Time
}

// civilSlot is the claim slot of a local date: YYYY-MM-DD.
func civilSlot(d civilDate) string { return fmt.Sprintf("%04d-%02d-%02d", d.year, int(d.month), d.day) }

// parseCivilSlot is the date of a claim slot.
func parseCivilSlot(slot string) (civilDate, bool) {
	t, err := time.Parse("2006-01-02", slot)
	if err != nil {
		return civilDate{}, false
	}
	y, m, d := t.Date()
	return civilDate{year: y, month: m, day: d}, true
}

// digestSlotRetryable reports whether a recorded slot may be claimed again: failed definite below
// three attempts (the ClaimAndOwnSlackSend rule).
func digestSlotRetryable(state string, attempts int32) bool {
	return state == "failed_definite" && attempts < 3
}

// oldestDueDigest is the owner's oldest eligible local date, if any.
//
// A date D is eligible when its due instant (digest time read in the owner's zone on D) lies in
// (max(now - 48 h, digest_set_at), now]; D is after the latest recorded digest slot, or is that slot
// and its row is failed definite below three attempts (so a slot with any other row is final, and a
// date before the latest slot is never offered); and the owner has no digest in flight. Of several
// eligible dates the oldest is returned.
func oldestDueDigest(row store.ListSlackDigestOwnersRow, now time.Time) (digestCandidate, bool) {
	if !row.DigestAt.Valid || row.Inflight {
		return digestCandidate{}, false
	}
	loc, _, _ := EffectiveTZ(row.FencedTz)
	at := minutesOf(row.DigestAt)
	lower := now.Add(-digestLookback)
	if row.DigestSetAt.Valid && row.DigestSetAt.Time.After(lower) {
		lower = row.DigestSetAt.Time
	}
	today := civilDateOf(now, loc)
	// Local dates, oldest first: the 48 h bound reaches three local dates back when a spring-forward
	// change shortens a day in between (48 h elapsed is 49 h on the wall clock). A date after today is
	// never due.
	for shift := -3; shift <= 0; shift++ {
		d := today.addDays(shift)
		due := localInstant(d, at/60, at%60, loc)
		if !due.After(lower) || due.After(now) {
			continue
		}
		slot := civilSlot(d)
		switch {
		case slot > row.LatestSlot:
		case slot == row.LatestSlot && recordedRetryable(row, slot):
		default:
			continue
		}
		return digestCandidate{owner: row.UserID, slot: slot, due: due}, true
	}
	return digestCandidate{}, false
}

// recordedRetryable reports whether the owner's recorded row of slot is retryable. The row arrays
// are parallel and ordered by slot; a slot outside them is not eligible.
func recordedRetryable(row store.ListSlackDigestOwnersRow, slot string) bool {
	for i, s := range row.Slots {
		if s == slot && i < len(row.States) && i < len(row.Attempts) {
			return digestSlotRetryable(row.States[i], row.Attempts[i])
		}
	}
	return false
}

// selectDigest pages through every deliverable owner with a digest time, starts a zone refresh for
// stale owners as it goes (at most schedDigestTZRefreshes per scan; the rest wait for a later tick
// and are still tested for a due digest with the zone they have), and offers the owners with an eligible slot, oldest due first, at most
// schedDigestBatch of them that were actually queued (an owner whose event is already queued or
// waiting on a timer does not use up the cap, so a slow pacer cannot starve the owners behind it). A
// full drain channel ends the offering for this tick: the rest would be dropped, and logged, one by
// one, and the next tick selects them again.
// The page size only bounds one read: the due test runs over every page, so no owner is dropped by a
// limit that came before it. A failed page ends the scan and offers what was found; the next tick
// scans again. Without a digest source nothing is selected.
func (s *scheduler) selectDigest(ctx context.Context) {
	if s.n.digestSource == nil {
		return
	}
	now := s.n.now()
	var cands []digestCandidate
	after := uuid.Nil
	refreshes := 0
	for ctx.Err() == nil {
		rows, err := s.digestPage(ctx, after)
		if err != nil {
			s.n.logf("select digest owners", err)
			break
		}
		for _, r := range rows {
			if refreshes < schedDigestTZRefreshes && s.n.lazyTZRefresh(r.UserID, tzInputOfDigestOwner(r)) {
				refreshes++
			}
			if c, ok := oldestDueDigest(r, now); ok {
				cands = append(cands, c)
			}
		}
		if len(rows) < schedDigestPage {
			break
		}
		after = rows[len(rows)-1].UserID
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].due.Equal(cands[j].due) {
			return cands[i].due.Before(cands[j].due)
		}
		return cands[i].owner.String() < cands[j].owner.String()
	})
	offered := 0
	for _, c := range cands {
		if offered >= schedDigestBatch {
			break
		}
		switch s.tryOffer(schedEvent{kind: schedDigest, owner: c.owner, slot: c.slot, due: c.due}) {
		case offerQueued:
			offered++
		case offerFull:
			return
		}
	}
}

func (s *scheduler) digestPage(ctx context.Context, after uuid.UUID) ([]store.ListSlackDigestOwnersRow, error) {
	sctx, cancel := context.WithTimeout(ctx, schedStoreTimeout)
	defer cancel()
	return s.st.ListSlackDigestOwners(sctx, store.ListSlackDigestOwnersParams{After: after, Page: schedDigestPage})
}

// --- the drain

// handleDigest is a digest event on the drain.
//
//  1. Eligibility is re-applied from fresh state: the digest is still on, the slot's due instant is
//     recomputed from the CURRENT time and zone and is not after now, not at or before the moment
//     the time was last changed and not older than digestLookback, and the slot is not final. Nothing
//     re-checks the owner's latest recorded slot: only this drain claims digest slots, but the event's
//     key is released before it is handled, so a later tick can queue a second event for the same
//     owner meanwhile. Both normally name the same oldest slot and the per-slot final check stops the
//     second; only a zone change between the two selections could let an earlier date be claimed
//     after a later one, which still sends at most one digest per local date.
//  2. Later than digestLateAfter after due: claim the slot only to record skipped_late and release
//     its rows. No DM is resolved and no Slack call is made.
//  3. Otherwise: verified DM, readiness, claim, then every read. A read error finishes the claim as
//     failed before the call.
//  4. Nothing to say (no owned digest notice, no counter, no waiting, finished or scheduled line;
//     usage alone never counts): skipped_empty.
//  5. Wait out the channel's not-before, check the cutoff again immediately before the claim is
//     marked started (PRD D9), mark it started, post once, finish by the outcome.
func (n *Notifier) handleDigest(ctx context.Context, ev schedEvent) {
	s := n.sched
	qs := s.st
	if n.digestSource == nil {
		return
	}
	view := n.viewFor(ctx, ev.owner)()
	dg := view.digest
	if !dg.on {
		return // the digest was turned off since the slot was selected
	}
	date, ok := parseCivilSlot(ev.slot)
	if !ok {
		n.logger.Warn("slack notifier: a digest event carries a slot that is not a date", "owner", ev.owner.String())
		return
	}
	due := localInstant(date, dg.atMin/60, dg.atMin%60, dg.loc)
	now := n.now()
	if due.After(now) {
		return // the time moved later since the slot was selected
	}
	if !due.After(now.Add(-digestLookback)) {
		return // the event aged out of the lookback while it was queued: no late claim is recorded for it
	}
	if !due.After(dg.setAt) {
		return // the time was changed after this slot's due instant: that date is not owed
	}
	switch row, err := qs.GetSlackScheduledSend(ctx, store.GetSlackScheduledSendParams{UserID: ev.owner, Kind: kindDigest, Slot: ev.slot}); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		n.logf("read digest slot", err)
		return
	case !digestSlotRetryable(row.State, row.Attempts):
		return // final, or in flight
	}

	if n.now().After(due.Add(digestLateAfter)) {
		n.digestSkipLate(ctx, ev, date)
		return
	}

	channel, slackID, verdict := n.verifier.VerifiedDM(ctx, ev.owner)
	if verdict != VerdictMatch {
		return // undeliverable or unproven: the next tick selects the owner again
	}
	if ready, at := s.sp.ScheduledReady(channel, PriorityTelemetry, 1); !ready {
		s.offerAt(ev, at)
		return
	}
	claim, err := n.claimDigest(ctx, ev)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		n.logf("claim digest", err)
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

	rctx, cancel := context.WithTimeout(ctx, digestReadTimeout)
	content, err := n.readDigest(rctx, ev, date, claim)
	cancel()
	if err != nil {
		failBeforeCall("read the daily digest", err)
		return
	}
	if content.empty {
		// The settings are re-read first: a digest turned off or moved during the reads is released
		// unsent, not finalized. The slot passed the lateness check above before the reads, and the reads
		// can cross the cutoff: a slot past it under the fresh due time is recorded late (as any other
		// slot read that late is), not empty.
		freshDue, fence, owed := n.digestStillOwed(ctx, ev.owner, date)
		if !owed {
			n.releaseDigestUnsent(ctx, id)
			return
		}
		if n.now().After(freshDue.Add(digestLateAfter)) {
			n.finishDigestLate(ctx, id, ev, freshDue, fence)
			return
		}
		n.finishDigestSkipped(ctx, id, "skipped_empty", false, fence)
		return
	}

	if nb := s.sp.ScheduledNotBefore(channel); !nb.IsZero() {
		if d := nb.Sub(n.now()); d > 0 {
			if err := s.sleep(ctx, min(d, scheduledMaxWait)); err != nil {
				failBeforeCall("wait for the channel", err)
				return
			}
		}
	}
	// The digest may have been turned off, or its time or zone changed, during the claim, the reads and
	// the wait: re-read and give the attempt back unsent, releasing the owned rows, so nothing posts
	// after the owner turned it off, and the cutoff below uses the due time under the current settings.
	freshDue, fence, owed := n.digestStillOwed(ctx, ev.owner, date)
	if !owed {
		n.releaseDigestUnsent(ctx, id)
		return
	}
	// PRD D9: the cutoff is checked here, immediately before the claim is marked started; the check
	// that follows reads no clock and makes no call.
	if n.now().After(freshDue.Add(digestLateAfter)) {
		n.finishDigestLate(ctx, id, ev, freshDue, fence)
		return
	}
	if content.overflow > 0 && content.overflowID == uuid.Nil {
		// A count with no counter row to subtract it from would be reported again by every send.
		failBeforeCall("mark the daily digest started", errors.New("overflow count without its counter row"))
		return
	}
	// The start waits on the settings and user row locks of its fence: it runs under the same short
	// deadline as the claim, so an open transaction cannot stall the drain.
	sctx, scancel := context.WithTimeout(ctx, s.claimTimeout())
	started, err := qs.MarkSlackSendStarted(sctx, store.MarkSlackSendStartedParams{
		ID: id, Boot: s.boot, OverflowReported: content.overflow,
		OverflowItemID: pgtype.UUID{Bytes: content.overflowID, Valid: content.overflowID != uuid.Nil},
		FenceDigest:    true, FenceDigestAt: fence.at, FenceDigestSetAt: fence.setAt, FenceTz: fence.tz,
	})
	scancel()
	if err != nil {
		// The start may have committed with its answer lost (a timeout or a dropped connection). This
		// caller made no Slack request either way: a still-claimed slot fails before the call as usual,
		// and a slot the start did move to sending is released unsent under this boot, so recovery never
		// reads it as an ambiguous send and consumes its notices.
		n.logf("mark the daily digest started", err)
		fenced := int32(-1)
		s.finish(ctx, "failed before call", func(c context.Context) (int32, error) {
			r, e := qs.FinishSlackSendFailedBeforeCall(c, store.FinishSlackSendFailedBeforeCallParams{ID: id, Boot: s.boot})
			fenced = r.Fenced
			return r.Fenced, e
		})
		if fenced == 0 {
			n.releaseDigestUnsent(ctx, id)
		}
		return
	}
	if started == 0 {
		// Either the claim moved (recovery resolved it, another owner holds it) or the owner saved the
		// digest settings after the re-read above. The release is fenced on this claim still being
		// held, so it gives the attempt back only in the second case and is a no-op in the first.
		n.logger.Warn("slack notifier: the digest claim moved or its settings changed before its send; nothing was posted", "claim", id.String())
		n.releaseDigestUnsent(ctx, id)
		return
	}
	// PRD D9 again, after the start: its lock wait can cross the cutoff. Nothing has been sent, so the
	// slot is released unsent and the next tick records it skipped_late.
	if n.now().After(freshDue.Add(digestLateAfter)) {
		n.logger.Info("slack notifier: the digest start crossed its cutoff; released unsent", "claim", id.String())
		n.releaseDigestUnsent(ctx, id)
		return
	}
	blocks, fallback := digestBlocks(content.in)
	n.sendAndFinish(ctx, startedSend{
		owner: ev.owner, channel: channel, slackID: slackID, claim: id, fallback: fallback, blocks: blocks,
		what:    "the daily digest",
		reoffer: func(at time.Time) { s.offerAt(ev, at) },
	})
}

// digestStillOwed re-reads the owner's settings and reports the slot's due instant under the current
// time and zone, and whether the slot of date is still owed: the digest is on, that instant is not
// after now and not older than digestLookback, and the time was not changed after it. A failed read gives the defaults, which have no
// digest, so it is not owed: an unreadable setting never sends.
//
// It also returns the stored values the answer was computed from: the transition that acts on the
// answer is fenced on them, so a save after this read refuses it instead of finalizing a slot under
// settings the owner has already changed.
func (n *Notifier) digestStillOwed(ctx context.Context, owner uuid.UUID, date civilDate) (time.Time, digestFence, bool) {
	dg := n.viewFor(ctx, owner)().digest
	if !dg.on {
		return time.Time{}, digestFence{}, false
	}
	due := localInstant(date, dg.atMin/60, dg.atMin%60, dg.loc)
	now := n.now()
	return due, dg.fence, !due.After(now) && due.After(now.Add(-digestLookback)) && due.After(dg.setAt)
}

// finishDigestSkipped finishes a claimed digest slot as skipped_empty or skipped_late, fenced on the
// settings the decision was made with. When the finish is refused while this process still holds the
// claim, the settings changed after the decision: the slot is released unsent instead (no attempt
// spent, no row consumed), so a rescheduled digest for the same date can still be claimed.
func (n *Notifier) finishDigestSkipped(ctx context.Context, id uuid.UUID, state string, release bool, fence digestFence) {
	s := n.sched
	s.finish(ctx, strings.ReplaceAll(state, "_", " "), func(c context.Context) (int32, error) {
		r, e := s.st.FinishSlackSendSkipped(c, store.FinishSlackSendSkippedParams{
			State: state, ID: id, Boot: s.boot, Release: release,
			FenceDigest: true, FenceDigestAt: fence.at, FenceDigestSetAt: fence.setAt, FenceTz: fence.tz,
		})
		if e != nil || r.Fenced == 1 {
			return r.Fenced, e
		}
		rel, e := s.st.ReleaseSlackSendUnsent(c, store.ReleaseSlackSendUnsentParams{ID: id, Boot: s.boot})
		if e == nil && rel.Fenced == 1 {
			n.logger.Info("slack notifier: digest settings changed before its finish; released unsent", "claim", id.String(), "finish", state)
		}
		return rel.Fenced, e
	})
}

// releaseDigestUnsent gives a claimed digest's attempt back and releases its owned rows with no
// failure stamped: the slot was not sent and no Slack call was made.
func (n *Notifier) releaseDigestUnsent(ctx context.Context, id uuid.UUID) {
	s := n.sched
	s.finish(ctx, "released unsent (digest changed)", func(c context.Context) (int32, error) {
		r, e := s.st.ReleaseSlackSendUnsent(c, store.ReleaseSlackSendUnsentParams{ID: id, Boot: s.boot})
		return r.Fenced, e
	})
}

// claimDigest claims the event's slot, owning the owner's digest-route rows created within the last
// seven days (the statement's retention boundary is claim time). pgx.ErrNoRows = the slot is not
// claimable.
//
// The claim takes plain FOR UPDATE row locks, so it runs under digestClaimTimeout: a row another
// transaction holds must not stall the notifier's shared drain. A timeout is a claim error and the
// slot is offered again on a later tick. If the statement committed but its answer was lost, the
// claim is left 'claimed' under this boot and RecoverSlackSends resolves it once it is stale.
func (n *Notifier) claimDigest(ctx context.Context, ev schedEvent) (store.ClaimAndOwnSlackSendRow, error) {
	ctx, cancel := context.WithTimeout(ctx, n.sched.claimTimeout())
	defer cancel()
	return n.sched.st.ClaimAndOwnSlackSend(ctx, store.ClaimAndOwnSlackSendParams{
		UserID: ev.owner, Kind: kindDigest, Slot: ev.slot, Boot: n.sched.boot,
		SlotEnd: pgtype.Timestamptz{Time: n.now(), Valid: true},
	})
}

// digestSkipLate records a slot that is past its catch-up bound: the claim is taken only to be
// finished as skipped_late with its rows released for the next digest, or released unsent when the
// settings changed during the claim. Nothing is resolved or sent.
// date is the slot's local date; the due instant is recomputed from the settings read after the claim.
func (n *Notifier) digestSkipLate(ctx context.Context, ev schedEvent, date civilDate) {
	claim, err := n.claimDigest(ctx, ev)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		n.logf("claim digest (late)", err)
		return
	}
	// The settings can change while the slot is claimed: finalize skipped_late only while the slot is
	// still owed and still late under the current settings; otherwise give the attempt back unsent, so
	// a re-enabled or moved digest can still be selected.
	freshDue, fence, owed := n.digestStillOwed(ctx, ev.owner, date)
	if !owed || !n.now().After(freshDue.Add(digestLateAfter)) {
		n.releaseDigestUnsent(ctx, claim.ClaimID)
		return
	}
	n.finishDigestLate(ctx, claim.ClaimID, ev, freshDue, fence)
}

// finishDigestLate finishes a claimed digest slot as skipped_late with its rows released, the one
// place both late paths (before the claim and at the cutoff check before the start) end. It logs how
// late the digest was against the recomputed due instant and the one the scheduler selected.
func (n *Notifier) finishDigestLate(ctx context.Context, claimID uuid.UUID, ev schedEvent, due time.Time, fence digestFence) {
	n.logger.Info("slack notifier: daily digest skipped as late",
		"owner", ev.owner.String(), "slot", ev.slot, "late_by", n.now().Sub(due).Round(time.Second).String(),
		"due", due.UTC().Format(time.RFC3339), "selected_due", ev.due.UTC().Format(time.RFC3339))
	n.finishDigestSkipped(ctx, claimID, "skipped_late", true, fence)
}

// digestContent is what a digest drain read: the rendered input, what the claim must be told about
// the counter, and whether there is nothing to send.
type digestContent struct {
	in         digestInput
	overflow   int32
	overflowID uuid.UUID
	empty      bool
}

// readDigest reads everything the digest renders: the rows the claim owns and the owner's counter,
// the open decisions and usage, and the finished runs and schedule fires of the data windows. Any
// read error is returned.
//
// Both windows are (after, upto] and end at this claim's claimed_at (minus digestWindowLag for the
// finished runs), and start where the owner's latest POSTED digest's window ended: finished runs
// after claimed_at of that digest minus digestWindowLag, schedule fires after its claimed_at; with
// no posted digest, 24 hours before the window's own upto. The two windows differ because the lag
// protects a run from a late-committing transaction and would lose a high-frequency schedule's single
// overwritten last_fire (digestWindowLag).
//
// The reads are bounded by what is displayed: six reads (owned rows, data source, cutoff, finished
// runs and their count, schedule fires) and the base URL, then at most digestSectionCap run contexts
// for the finished lines and, for the Scheduled lines still free after the fires, at most as many
// notices, each one run context and one title. A notice past those lines is counted in the section's
// "N more in uzi" and consumed by the send without being read.
func (n *Notifier) readDigest(ctx context.Context, ev schedEvent, date civilDate, claim store.ClaimAndOwnSlackSendRow) (digestContent, error) {
	qs := n.sched.st
	items, err := qs.ListSlackOwnedItems(ctx, claim.ClaimID)
	if err != nil {
		return digestContent{}, fmt.Errorf("read owned deferred items: %w", err)
	}
	data, err := n.digestSource.Digest(ctx, ev.owner)
	if err != nil {
		return digestContent{}, fmt.Errorf("read the digest data: %w", err)
	}
	claimedAt := claim.ClaimedAt.Time
	runsUpto := claimedAt.Add(-digestWindowLag)
	runsAfter, firesAfter := runsUpto.Add(-digestFirstWindow), claimedAt.Add(-digestFirstWindow)
	switch cut, err := qs.GetSlackDigestCutoff(ctx, ev.owner); {
	case err == nil:
		// The previous digest's windows ended at its claimed_at (fires) and at its claimed_at minus the
		// lag (runs): start exactly there.
		runsAfter, firesAfter = cut.Time.Add(-digestWindowLag), cut.Time
	case !errors.Is(err, pgx.ErrNoRows):
		return digestContent{}, fmt.Errorf("read the digest cutoff: %w", err)
	}
	tstz := func(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }
	finished, err := qs.ListSlackDigestFinishedRuns(ctx, store.ListSlackDigestFinishedRunsParams{UserID: ev.owner, After: tstz(runsAfter), Upto: tstz(runsUpto)})
	if err != nil {
		return digestContent{}, fmt.Errorf("read finished runs: %w", err)
	}
	finishedTotal, err := qs.CountSlackDigestFinishedRuns(ctx, store.CountSlackDigestFinishedRunsParams{UserID: ev.owner, After: tstz(runsAfter), Upto: tstz(runsUpto)})
	if err != nil {
		return digestContent{}, fmt.Errorf("count finished runs: %w", err)
	}
	fires, err := qs.ListSlackDigestScheduleFires(ctx, store.ListSlackDigestScheduleFiresParams{UserID: ev.owner, After: tstz(firesAfter), Upto: tstz(claimedAt)})
	if err != nil {
		return digestContent{}, fmt.Errorf("read schedule fires: %w", err)
	}

	base, _ := n.baseURL(ctx)
	cache := &runCache{n: n, ctx: ctx, m: map[uuid.UUID]*store.GetSlackRunContextRow{}}
	in := digestInput{
		date: date, base: strings.TrimRight(strings.TrimSpace(base), "/"),
		now:           data.ReadAt,
		decisions:     data.Decisions,
		moreDecisions: data.MoreDecisions,
		usage:         data.Usage,
		fires:         fires,
		finishedTotal: int(finishedTotal),
	}
	if in.now.IsZero() {
		in.now = n.now()
	}
	for i, r := range finished {
		if i >= digestSectionCap {
			break
		}
		rc, err := cache.get(r.ID)
		if err != nil {
			return digestContent{}, fmt.Errorf("load run context (finished run): %w", err)
		}
		in.finished = append(in.finished, digestFinished{row: r, rc: rc})
	}

	// The Scheduled section lists the fires first and then the notices, ten lines in all. Only the
	// notices that fit are read; every row a digest-route notice can be (key notif:<id>, written only by
	// deferNotification) renders a line, so the rest are counted without a read.
	room := max(digestSectionCap-len(fires), 0)
	var out digestContent
	owned := 0
	for _, it := range items {
		if it.Class == "overflow" {
			in.counter += it.Folded
			out.overflow += it.Folded
			out.overflowID = it.ID
			continue
		}
		owned++
		if len(in.notices) >= room {
			in.moreNotices++
			continue
		}
		// The line carries no link here: the renderer adds the run's page as a droppable link.
		text, ok, err := n.itemSummaryLine(ctx, ev.owner, it, cache, "")
		if err != nil {
			return digestContent{}, err
		}
		if ok {
			notice := digestNotice{text: text}
			if it.RunID.Valid {
				notice.run = uuid.UUID(it.RunID.Bytes)
			}
			in.notices = append(in.notices, notice)
		}
	}
	out.in = in
	out.empty = owned == 0 && in.counter == 0 && len(in.shownDecisions()) == 0 &&
		len(finished) == 0 && finishedTotal == 0 && len(fires) == 0
	return out, nil
}
