package slacksvc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The scheduler (PRD #4850 module 7). One goroutine ticks once a minute and only SELECTS work: it
// resolves in-flight claims that no live sender holds, runs the hourly sweeps, picks the owners
// whose quiet window is over and the pending decisions due a retry, and ENQUEUES one event per
// owner. The notifier's single drain goroutine handles those events (flush.go) interleaved with
// today's events, so every write that defers, folds or owns rows runs serialized there. A timer
// that re-offers an owner (a refused post waits for its ready instant) also only enqueues.
//
// It is on only when the preferences store implements ScheduledStore, the poster implements
// ScheduledPoster and the notifier was given a boot id (WithBootID); otherwise the notifier behaves
// as before. Selection is state-derived (what is outstanding in the database), so an event that is
// dropped, or lost with the process, is found again by the next tick.

// ScheduledStore is the slice of the store the scheduler, the quiet-hours flush and the decision
// retry need. It is discovered on the notifier's preferences store (the way QuietStore is) and is
// not part of NotifierStore. *store.Queries satisfies it.
type ScheduledStore interface {
	QuietStore

	RecoverSlackSends(ctx context.Context, arg store.RecoverSlackSendsParams) (store.RecoverSlackSendsRow, error)
	ClaimSlackFlushCandidates(ctx context.Context, lim int32) ([]store.ClaimSlackFlushCandidatesRow, error)
	ClaimAndOwnSlackSend(ctx context.Context, arg store.ClaimAndOwnSlackSendParams) (store.ClaimAndOwnSlackSendRow, error)
	ListSlackOwnedItems(ctx context.Context, claimID uuid.UUID) ([]store.ListSlackOwnedItemsRow, error)
	ListSlackSummaryDecisions(ctx context.Context, arg store.ListSlackSummaryDecisionsParams) ([]store.SlackDeferredItem, error)
	GetSlackSummaryNotificationTitle(ctx context.Context, arg store.GetSlackSummaryNotificationTitleParams) (string, error)
	MarkSlackSendStarted(ctx context.Context, arg store.MarkSlackSendStartedParams) (int64, error)
	FinishSlackSendSkipped(ctx context.Context, arg store.FinishSlackSendSkippedParams) (store.FinishSlackSendSkippedRow, error)
	FinishSlackSendFailedBeforeCall(ctx context.Context, arg store.FinishSlackSendFailedBeforeCallParams) (store.FinishSlackSendFailedBeforeCallRow, error)
	FinishSlackSendPosted(ctx context.Context, arg store.FinishSlackSendPostedParams) (store.FinishSlackSendPostedRow, error)
	FinishSlackSendAmbiguous(ctx context.Context, arg store.FinishSlackSendAmbiguousParams) (store.FinishSlackSendAmbiguousRow, error)
	FinishSlackSendFailedDefinite(ctx context.Context, arg store.FinishSlackSendFailedDefiniteParams) (store.FinishSlackSendFailedDefiniteRow, error)
	ReleaseSlackSendUnsent(ctx context.Context, arg store.ReleaseSlackSendUnsentParams) (store.ReleaseSlackSendUnsentRow, error)

	ClaimPendingSlackDecisions(ctx context.Context, lim int32) ([]store.ClaimPendingSlackDecisionsRow, error)
	RecordSlackDeferredFailure(ctx context.Context, ids []uuid.UUID) (int64, error)
	SetSlackDecisionAttempted(ctx context.Context, arg store.SetSlackDecisionAttemptedParams) (store.SetSlackDecisionAttemptedRow, error)
	RestoreSlackDecisionAttempted(ctx context.Context, arg store.RestoreSlackDecisionAttemptedParams) (int64, error)
	MarkSlackDecisionStale(ctx context.Context, arg store.MarkSlackDecisionStaleParams) (int64, error)

	MarkStaleSlackDecisions(ctx context.Context) (store.MarkStaleSlackDecisionsRow, error)
	ListSlackUsersOverDeferredBound(ctx context.Context, lim int32) ([]uuid.UUID, error)
	RepairSlackDeferredBound(ctx context.Context, userID uuid.UUID) (int32, error)
	DeleteConsumedSlackDeferredItems(ctx context.Context, lim int32) (int64, error)
	DeleteExpiredSlackDeferredItems(ctx context.Context, arg store.DeleteExpiredSlackDeferredItemsParams) (int64, error)

	// The daily digest's reads (digest.go): the owner scan the scheduler pages through, the slot's
	// claim row, and the data sections' windows.
	ListSlackDigestOwners(ctx context.Context, arg store.ListSlackDigestOwnersParams) ([]store.ListSlackDigestOwnersRow, error)
	GetSlackScheduledSend(ctx context.Context, arg store.GetSlackScheduledSendParams) (store.SlackScheduledSend, error)
	GetSlackDigestCutoff(ctx context.Context, userID uuid.UUID) (pgtype.Timestamptz, error)
	ListSlackDigestFinishedRuns(ctx context.Context, arg store.ListSlackDigestFinishedRunsParams) ([]store.ListSlackDigestFinishedRunsRow, error)
	CountSlackDigestFinishedRuns(ctx context.Context, arg store.CountSlackDigestFinishedRunsParams) (int32, error)
	ListSlackDigestScheduleFires(ctx context.Context, arg store.ListSlackDigestScheduleFiresParams) ([]store.ListSlackDigestScheduleFiresRow, error)
}

var _ ScheduledStore = (*store.Queries)(nil)

// WithBootID sets this API process's boot id, the owner_instance every scheduled send it claims
// carries. The scheduler is off without one: the claims of a process are fenced on it, and a claim
// left by another boot id is what recovery resolves.
func WithBootID(id uuid.UUID) NotifierOption {
	return func(n *Notifier) { n.bootID = id }
}

const (
	// schedTickEvery is the scheduler's period.
	schedTickEvery = time.Minute
	// schedHourly is the period of the decision sweep, the bound repair and the retention deletes.
	schedHourly = time.Hour
	// schedFlushBatch is how many owners one tick may take for a flush, in ClaimSlackFlushCandidates'
	// rotation order (least recently checked first, then oldest slot).
	schedFlushBatch = 100
	// schedRetryBatch is how many pending decisions one tick may take for a retry.
	schedRetryBatch = 50
	// schedDigestBatch is how many owners one tick may offer a digest, oldest due first. The quiet
	// flush keeps its own schedFlushBatch: the two selectors never share a cap.
	schedDigestBatch = 100
	// schedDigestPage is the keyset page of the digest owner scan (ListSlackDigestOwners): the due
	// test runs in Go over every page, so the page size bounds one read, never the owners considered.
	schedDigestPage = 200
	// schedDigestTZRefreshes is how many background zone fetches (users.info) one digest scan may
	// start. It bounds the burst one scan admits, not how many run at once: a slow scan's fetches can
	// still be in flight when the next scan starts (each is bounded by tzLazyTimeout). The owners past
	// it are still scanned for a due digest and refreshed on a later scan.
	schedDigestTZRefreshes = 10
	// schedStaleSecs is how old an in-flight claim of this boot must be (database clock) before
	// recovery resolves it as one no live sender holds.
	schedStaleSecs = 600
	// schedRecoverTries bounds the recovery at start.
	schedRecoverTries = 3
	// schedQueue bounds the drain channel. A full channel drops the event; selection is
	// state-derived, so the next tick offers it again.
	schedQueue = 256
	// schedRepairBatch, schedRetentionBatch and schedRetentionRounds bound one hourly pass.
	schedRepairBatch     = 100
	schedRetentionBatch  = 500
	schedRetentionRounds = 10
	// schedStoreTimeout bounds one store call the scheduler goroutine makes.
	schedStoreTimeout = 30 * time.Second
	// schedFinishTimeout bounds one attempt of a claim's finish, which runs detached from the
	// drain's context so a shutdown never leaves a claim half finished.
	schedFinishTimeout = 10 * time.Second
	// schedFinishTries is how often a finish is attempted in process.
	schedFinishTries = 3
	// tzLazyTimeout bounds the background zone fetch a drained read of a stale owner starts.
	tzLazyTimeout = 15 * time.Second
	// kindQuietFlush is the slack_scheduled_sends.kind of a quiet-hours summary.
	kindQuietFlush = "quiet_flush"
	// kindDigest is the slack_scheduled_sends.kind of a daily digest; its slot is a local date.
	kindDigest = "digest"
)

type schedKind int

const (
	// schedFlush: one owner's quiet window is over and rows or decisions wait.
	schedFlush schedKind = iota + 1
	// schedRetry: pending decisions of one owner are due a re-post.
	schedRetry
	// schedRepair: one owner is over the 200-row bound.
	schedRepair
	// schedDigest: one owner's daily digest for one local date is due (digest.go).
	schedDigest
)

// schedEvent is one owner's unit of scheduled work for the drain.
type schedEvent struct {
	kind  schedKind
	owner uuid.UUID
	// slot and slotEnd name the flush's claim (ClaimSlackFlushCandidates).
	slot    string
	slotEnd time.Time
	// rows are the pending decisions a retry event still has to attempt, oldest first.
	rows []store.ClaimPendingSlackDecisionsRow
	// due is the instant a digest event's slot (the local date in slot) fell due when it was selected.
	// The drain recomputes it from the owner's current settings and decides on that one; this one is
	// only logged beside it when a digest is skipped late (digest.go finishDigestLate).
	due time.Time
}

// schedKey is the dedupe identity of an event: at most one is queued or waiting on a timer per
// (kind, owner).
type schedKey struct {
	kind  schedKind
	owner uuid.UUID
}

func (e schedEvent) key() schedKey { return schedKey{e.kind, e.owner} }

// claimTimeout is the deadline of the digest claim statement.
func (s *scheduler) claimTimeout() time.Duration {
	if s.claimTimeoutOverride > 0 {
		return s.claimTimeoutOverride
	}
	return digestClaimTimeout
}

// scheduler is the scheduled-send machinery of one notifier.
type scheduler struct {
	n    *Notifier
	st   ScheduledStore
	sp   ScheduledPoster
	boot uuid.UUID

	ch chan schedEvent

	mu     sync.Mutex
	queued map[schedKey]struct{}
	// stops holds the cancel function of every timer still waiting, by an id the timer's callback
	// uses to remove itself.
	stops   map[uint64]func() bool
	stopSeq uint64
	closed  bool

	// afterFunc runs f once after d and returns the function that cancels it; sleep waits d (ending
	// early with ctx's error). Both are injectable for tests.
	afterFunc func(d time.Duration, f func()) (stop func() bool)
	sleep     func(ctx context.Context, d time.Duration) error
	// claimTimeoutOverride, when positive, replaces digestClaimTimeout (test-only hook).
	claimTimeoutOverride time.Duration

	// lastHourly is when the hourly pass last ran; only tick touches it.
	lastHourly time.Time

	// recovered is true once RecoverSlackSends has returned nil at least once in this process (at
	// start or on any tick). Until then a claim left by an earlier boot may still hold a counter
	// report that only recovery subtracts, so nothing deletes an overflow counter and no digest is
	// selected. pendingCounterSweep says an hourly pass ran before that, so its counter deletes were
	// skipped; the first tick whose recovery succeeds makes them up. recovered is set by recoverClaims
	// (recoverAtStart before the goroutine starts, or a tick); pendingCounterSweep is only touched by
	// tick (hourly and sweepPendingCounters), never by recoverAtStart.
	recovered           bool
	pendingCounterSweep bool
}

// schedProgress counts what the scheduler and its drain have done, for ScheduledQuiesced.
type schedProgress struct {
	ticks   atomic.Int64 // ticks that ran to the end after a successful recovery (digest selection included)
	offered atomic.Int64 // events put on the drain channel
	handled atomic.Int64 // scheduled events the drain handled to the end
	timers  atomic.Int64 // offers still waiting on a timer
}

// ScheduledQuiesced reports whether the scheduler has run at least one whole tick and every scheduled
// event it has offered since has been handled to the end, with no offer waiting on a timer. A test
// that expects nothing to be sent after a start waits for it, so that a send the first tick selected
// and the drain has not reached yet cannot pass for "nothing happened". It is a statement about the
// work already offered: a later tick can offer more.
func (n *Notifier) ScheduledQuiesced() bool {
	p := &n.schedProgress
	// Load order matters. handled first: a handler registers any re-offer timer (timers+1) before its
	// handled count rises, so a handled value seen here implies its timer is visible below. offered
	// last: a timer that fired in between did offered+1 before timers-1, so it reads as not handled.
	handled := p.handled.Load()
	if p.timers.Load() != 0 || p.ticks.Load() == 0 {
		return false
	}
	return handled >= p.offered.Load()
}

// newScheduler returns the notifier's scheduler, or nil while it is off (no boot id, a preferences
// store or a poster without the scheduled capabilities).
func (n *Notifier) newScheduler() *scheduler {
	if n.bootID == uuid.Nil || n.prefs == nil {
		return nil
	}
	st, ok := n.prefs.(ScheduledStore)
	if !ok {
		return nil
	}
	sp, ok := n.poster.(ScheduledPoster)
	if !ok {
		return nil
	}
	return &scheduler{
		n: n, st: st, sp: sp, boot: n.bootID,
		ch:     make(chan schedEvent, schedQueue),
		queued: map[schedKey]struct{}{},
		stops:  map[uint64]func() bool{},
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
		sleep: pacerSleep,
	}
}

// run is the scheduler goroutine: recovery has run already, so it ticks at once (rows that waited
// out a restart are picked up without a minute's delay) and then every schedTickEvery until ctx
// ends.
func (s *scheduler) run(ctx context.Context) {
	defer s.close()
	s.tick(ctx)
	t := time.NewTicker(schedTickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx)
		}
	}
}

// close stops every pending timer and refuses further offers.
func (s *scheduler) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, stop := range s.stops {
		stop()
	}
	s.stops = map[uint64]func() bool{}
}

// recoverAtStart resolves claims no live sender holds, before the drain starts: three tries, then it
// proceeds (the per-tick recovery catches up).
func (s *scheduler) recoverAtStart(ctx context.Context) {
	for i := 0; i < schedRecoverTries && ctx.Err() == nil; i++ {
		if s.recoverClaims(ctx) == nil {
			return
		}
	}
}

// recoverClaims is RecoverSlackSends on the database clock: claims of another boot id, and claims of
// this one older than schedStaleSecs, are resolved by state (a claimed one failed definite, a
// sending one ambiguous), exactly the rows they own.
func (s *scheduler) recoverClaims(ctx context.Context) error {
	sctx, cancel := context.WithTimeout(ctx, schedStoreTimeout)
	defer cancel()
	row, err := s.st.RecoverSlackSends(sctx, store.RecoverSlackSendsParams{Boot: s.boot, StaleSecs: schedStaleSecs})
	if err != nil {
		s.n.logf("recover scheduled sends", err)
		return err
	}
	s.recovered = true
	if row.FailedDefinite > 0 || row.Ambiguous > 0 {
		s.n.logger.Info("slack notifier: recovered scheduled sends",
			"failed_definite", row.FailedDefinite, "ambiguous", row.Ambiguous, "released", row.Released, "consumed", row.Consumed)
	}
	return nil
}

// tick is one scheduler pass. It selects and enqueues; it posts nothing and writes no deferred row
// (the bound repair is enqueued to the drain).
func (s *scheduler) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	defer func() {
		// Only a tick that ran after a successful recovery counts: before it, digest selection is
		// skipped, and a test waiting for a settled scheduler must not take that tick as one.
		if s.recovered {
			s.n.schedProgress.ticks.Add(1)
		}
	}()
	now := s.n.now()
	_ = s.recoverClaims(ctx) // a failure is logged there; s.recovered gates what needs recovery done
	if s.lastHourly.IsZero() || now.Sub(s.lastHourly) >= schedHourly {
		s.lastHourly = now
		s.hourly(ctx)
	}
	s.sweepPendingCounters(ctx)
	s.selectFlush(ctx)
	s.selectRetry(ctx)
	if s.recovered {
		// A digest slot is claimed against counters and rows a claim of an earlier boot may still
		// own, so none is selected until a recovery has succeeded in this process.
		s.selectDigest(ctx)
	}
}

// hourly is the decision sweep, the bound repair work list and the retention deletes. A failure is
// logged and the next hour tries again. The retention delete that may remove an overflow counter
// runs with IncludeOverflow only after a recovery succeeded in this process (s.recovered): a counter
// is decremented by the recovery of the claim that reported it, so deleting it first could turn a
// later recovery's subtraction onto a replacement. That risk is only for a LEGACY claim (written
// before overflow_item_id existed, so with no counter row of its own): its recovery subtracts from
// whatever counter the owner has at that time. A claim that recorded overflow_item_id subtracts
// from exactly the row it read, which a deletion cannot redirect. Before recovery the hourly pass
// deletes everything else and marks the counter sweep pending.
func (s *scheduler) hourly(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, schedStoreTimeout)
	defer cancel()
	if _, err := s.st.MarkStaleSlackDecisions(sctx); err != nil {
		s.n.logf("sweep deferred decisions", err)
	}
	users, err := s.st.ListSlackUsersOverDeferredBound(sctx, schedRepairBatch)
	if err != nil {
		s.n.logf("list owners over the deferred bound", err)
	}
	for _, u := range users {
		s.offer(schedEvent{kind: schedRepair, owner: u})
	}
	s.retain(sctx, "delete consumed deferred items", s.st.DeleteConsumedSlackDeferredItems)
	includeOverflow := s.recovered
	ok := s.deleteExpired(sctx, includeOverflow)
	switch {
	case !includeOverflow:
		s.pendingCounterSweep = true
	case ok:
		s.pendingCounterSweep = false
	}
}

// sweepPendingCounters makes up the counter deletes an hourly pass skipped before any recovery
// succeeded: the first tick whose recovery has succeeded and finds the sweep pending makes one
// delete with IncludeOverflow (the same bounded rounds as the hourly pass) and clears the flag. A
// failed delete keeps it pending, so the next tick tries again; each attempt is bounded by one
// store timeout and schedRetentionRounds rounds. With recovery already successful and nothing
// pending it makes no call.
func (s *scheduler) sweepPendingCounters(ctx context.Context) {
	if !s.recovered || !s.pendingCounterSweep {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, schedStoreTimeout)
	defer cancel()
	if s.deleteExpired(sctx, true) {
		s.pendingCounterSweep = false
	}
}

// deleteExpired is the expired-rows retention delete, in rounds. includeOverflow lets it delete
// overflow counters too. It reports whether every round succeeded.
func (s *scheduler) deleteExpired(ctx context.Context, includeOverflow bool) bool {
	return s.retain(ctx, "delete expired deferred items", func(ctx context.Context, lim int32) (int64, error) {
		return s.st.DeleteExpiredSlackDeferredItems(ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: includeOverflow, Lim: lim})
	})
}

// retain runs one retention delete in rounds of schedRetentionBatch, at most schedRetentionRounds,
// stopping at a short round. A failure is logged and ends this delete only (a sibling delete still
// runs); it reports whether no round failed.
func (s *scheduler) retain(ctx context.Context, what string, fn func(context.Context, int32) (int64, error)) bool {
	for round := 0; round < schedRetentionRounds; round++ {
		n, err := fn(ctx, schedRetentionBatch)
		if err != nil {
			s.n.logf(what, err)
			return false
		}
		if n < schedRetentionBatch {
			break
		}
	}
	return true
}

// selectFlush takes up to schedFlushBatch owners whose quiet window is over and whose slot is
// claimable, chosen in the query's rotation order (least recently checked first, then oldest slot),
// and offers them oldest slot first (the order the query returns); the rest roll to the next tick.
func (s *scheduler) selectFlush(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, schedStoreTimeout)
	defer cancel()
	rows, err := s.st.ClaimSlackFlushCandidates(sctx, schedFlushBatch)
	if err != nil {
		s.n.logf("select flush candidates", err)
		return
	}
	for _, r := range rows {
		s.offer(schedEvent{kind: schedFlush, owner: r.UserID, slot: r.Slot, slotEnd: r.SlotEnd.Time})
	}
}

// selectRetry offers the owners with pending decisions due a retry (past their failure backoff),
// each with its rows, at most schedRetryBatch rows in all.
func (s *scheduler) selectRetry(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, schedStoreTimeout)
	defer cancel()
	rows, err := s.st.ClaimPendingSlackDecisions(sctx, schedRetryBatch)
	if err != nil {
		s.n.logf("select pending decisions", err)
		return
	}
	var order []uuid.UUID
	byOwner := map[uuid.UUID][]store.ClaimPendingSlackDecisionsRow{}
	for _, r := range rows {
		if _, seen := byOwner[r.UserID]; !seen {
			order = append(order, r.UserID)
		}
		byOwner[r.UserID] = append(byOwner[r.UserID], r)
	}
	for _, u := range order {
		s.offer(schedEvent{kind: schedRetry, owner: u, rows: byOwner[u]})
	}
}

// offer enqueues ev unless an event with its key is already queued or waiting on a timer, and
// reports whether it was queued. A full channel drops it and frees its key.
func (s *scheduler) offer(ev schedEvent) bool {
	return s.tryOffer(ev) == offerQueued
}

// offerResult is what happened to an offered event.
type offerResult int

const (
	// offerQueued: the event is on the channel.
	offerQueued offerResult = iota
	// offerDuplicate: an event with its key is already queued or waiting on a timer (or the scheduler
	// is closed); nothing was enqueued and nothing was logged.
	offerDuplicate
	// offerFull: the channel was full, so the event was dropped (and logged) and its key freed.
	offerFull
)

// tryOffer is offer that tells a duplicate from a full channel, for a selector that must stop at the
// first full-channel drop (selectDigest): every later offer of the same tick would fail the same way.
func (s *scheduler) tryOffer(ev schedEvent) offerResult {
	if !s.reserve(ev.key()) {
		return offerDuplicate
	}
	if !s.enqueue(ev) {
		return offerFull
	}
	return offerQueued
}

// offerAt is offer at instant at: the key is reserved now and the event is enqueued by a timer, so a
// tick in between does not queue the owner twice.
func (s *scheduler) offerAt(ev schedEvent, at time.Time) {
	d := at.Sub(s.n.now())
	if d <= 0 {
		s.offer(ev)
		return
	}
	if !s.reserve(ev.key()) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		delete(s.queued, ev.key())
		return
	}
	s.stopSeq++
	id := s.stopSeq
	s.n.schedProgress.timers.Add(1)
	s.stops[id] = s.afterFunc(d, func() {
		s.mu.Lock()
		delete(s.stops, id)
		closed := s.closed
		s.mu.Unlock()
		if !closed {
			s.enqueue(ev)
		}
		s.n.schedProgress.timers.Add(-1) // after the enqueue counted the event as offered
	})
}

func (s *scheduler) reserve(k schedKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if _, dup := s.queued[k]; dup {
		return false
	}
	s.queued[k] = struct{}{}
	return true
}

// enqueue sends an event whose key is reserved; a full channel drops it and frees the key.
func (s *scheduler) enqueue(ev schedEvent) bool {
	s.n.schedProgress.offered.Add(1) // before the send: the drain can handle the event at once
	select {
	case s.ch <- ev:
		return true
	default:
		s.n.schedProgress.offered.Add(-1)
		s.release(ev.key())
		s.n.logger.Warn("slack notifier: scheduled event queue full, dropping; the next tick selects it again", "owner", ev.owner.String())
		return false
	}
}

func (s *scheduler) release(k schedKey) {
	s.mu.Lock()
	delete(s.queued, k)
	s.mu.Unlock()
}

// handleScheduled is the drain's scheduled event. The event's key is freed first, so a handler can
// offer the same owner again.
func (n *Notifier) handleScheduled(ctx context.Context, ev schedEvent) {
	s := n.sched
	if s == nil {
		return
	}
	defer n.schedProgress.handled.Add(1)
	s.release(ev.key())
	switch ev.kind {
	case schedFlush:
		n.handleFlush(ctx, ev)
	case schedRetry:
		n.handleDecisionRetry(ctx, ev)
	case schedRepair:
		n.handleBoundRepair(ctx, ev.owner)
	case schedDigest:
		n.handleDigest(ctx, ev)
	}
}

// handleBoundRepair restores the 200-row bound for one owner (RepairSlackDeferredBound). It runs on
// the drain, where every deferral for the owner is issued, so it never overlaps one. The repair is
// bounded by writeTimeout (a child of the drain's context, so shutdown still cancels it): a row lock
// another transaction holds must not stall every other event on the drain.
func (n *Notifier) handleBoundRepair(ctx context.Context, owner uuid.UUID) {
	rctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	folded, err := n.sched.st.RepairSlackDeferredBound(rctx, owner)
	if err != nil {
		n.logf("repair deferred bound", err)
		return
	}
	if folded > 0 {
		n.logger.Info("slack notifier: folded deferred rows over the bound", "owner", owner.String(), "folded", folded)
	}
}

// finish runs one claim finish detached from ctx (a shutdown must not leave a claim half finished),
// retried up to schedFinishTries times in process. fn returns how many claims it fenced; zero means
// the claim moved (recovery resolved it) and is logged, not retried.
func (s *scheduler) finish(ctx context.Context, what string, fn func(ctx context.Context) (fenced int32, err error)) {
	var err error
	for try := 0; try < schedFinishTries; try++ {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), schedFinishTimeout)
		var fenced int32
		fenced, err = fn(fctx)
		cancel()
		if err == nil {
			if fenced == 0 {
				s.n.logger.Warn("slack notifier: scheduled send moved before its finish", "finish", what)
			}
			return
		}
	}
	s.n.logf("finish scheduled send ("+what+")", err)
}

// tzRefreshInput is what lazyTZRefresh decides on: whether the owner has a time that is read in their
// zone (quiet hours or a digest time), and the zone bookkeeping of the row read.
type tzRefreshInput struct {
	quietSet, digestSet bool
	resolvedID          pgtype.Text
	confirmedAt         pgtype.Timestamptz
	fetchedAt           pgtype.Timestamptz
	forID               pgtype.Text
}

// tzInputOfContext is the refresh input of a drained read of the owner's context.
func tzInputOfContext(row store.GetSlackNotifyContextRow) tzRefreshInput {
	return tzRefreshInput{
		quietSet:    row.QuietStart.Valid && row.QuietEnd.Valid,
		digestSet:   row.DigestAt.Valid,
		resolvedID:  row.SlackResolvedID,
		confirmedAt: row.SlackLinkConfirmedAt,
		fetchedAt:   row.SlackTzFetchedAt,
		forID:       row.SlackTzForID,
	}
}

// tzInputOfDigestOwner is the refresh input of one owner of the digest scan. Every row of that scan
// has a digest time.
func tzInputOfDigestOwner(row store.ListSlackDigestOwnersRow) tzRefreshInput {
	return tzRefreshInput{
		quietSet:    row.QuietStart.Valid && row.QuietEnd.Valid,
		digestSet:   row.DigestAt.Valid,
		resolvedID:  row.SlackResolvedID,
		confirmedAt: row.SlackLinkConfirmedAt,
		fetchedAt:   row.SlackTzFetchedAt,
		forID:       row.SlackTzForID,
	}
}

// lazyTZRefresh starts a bounded background zone fetch when a drained read finds an owner with quiet
// hours or a digest time whose last attempt for the current Slack id is older than a day (or was
// never made). The fetch is RefreshUserTZ(.., false), which re-checks the cadence itself and is
// single-flight per user, so repeated reads add no fetches; the owner's zone is then right for the
// window or digest time the next read computes. It never delays the drained event. It reports
// whether it started a fetch, so a caller scanning many owners can bound how many it starts.
func (n *Notifier) lazyTZRefresh(userID uuid.UUID, in tzRefreshInput) bool {
	if !in.quietSet && !in.digestSet {
		return false
	}
	if !in.resolvedID.Valid || in.resolvedID.String == "" || !in.confirmedAt.Valid {
		return false
	}
	if in.fetchedAt.Valid && in.forID.Valid && in.forID.String == in.resolvedID.String &&
		n.now().Sub(in.fetchedAt.Time) < tzRefreshEvery {
		return false
	}
	if _, running := n.lazyTZ.LoadOrStore(userID, struct{}{}); running {
		return false
	}
	go func() {
		defer n.lazyTZ.Delete(userID)
		ctx, cancel := context.WithTimeout(context.Background(), tzLazyTimeout)
		defer cancel()
		if err := n.RefreshUserTZ(ctx, userID, false); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			n.logf("refresh slack time zone (lazy)", err)
		}
	}()
	return true
}
