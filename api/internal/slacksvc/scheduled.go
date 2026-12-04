package slacksvc

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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
	// schedFlushBatch is how many owners one tick may take for a flush, oldest due first.
	schedFlushBatch = 100
	// schedRetryBatch is how many pending decisions one tick may take for a retry.
	schedRetryBatch = 50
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
)

type schedKind int

const (
	// schedFlush: one owner's quiet window is over and rows or decisions wait.
	schedFlush schedKind = iota + 1
	// schedRetry: pending decisions of one owner are due a re-post.
	schedRetry
	// schedRepair: one owner is over the 200-row bound.
	schedRepair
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
}

// schedKey is the dedupe identity of an event: at most one is queued or waiting on a timer per
// (kind, owner).
type schedKey struct {
	kind  schedKind
	owner uuid.UUID
}

func (e schedEvent) key() schedKey { return schedKey{e.kind, e.owner} }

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

	// lastHourly is when the hourly pass last ran; only tick touches it.
	lastHourly time.Time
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
	now := s.n.now()
	_ = s.recoverClaims(ctx)
	if s.lastHourly.IsZero() || now.Sub(s.lastHourly) >= schedHourly {
		s.lastHourly = now
		s.hourly(ctx)
	}
	s.selectFlush(ctx)
	s.selectRetry(ctx)
}

// hourly is the decision sweep, the bound repair work list and the retention deletes. A failure is
// logged and the next hour tries again.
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
	for _, del := range []struct {
		what string
		fn   func(context.Context, int32) (int64, error)
	}{
		{"delete consumed deferred items", s.st.DeleteConsumedSlackDeferredItems},
		{"delete expired deferred items", func(ctx context.Context, lim int32) (int64, error) {
			return s.st.DeleteExpiredSlackDeferredItems(ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: true, Lim: lim})
		}},
	} {
		for round := 0; round < schedRetentionRounds; round++ {
			n, err := del.fn(sctx, schedRetentionBatch)
			if err != nil {
				s.n.logf(del.what, err)
				break
			}
			if n < schedRetentionBatch {
				break
			}
		}
	}
}

// selectFlush offers the owners whose quiet window is over and whose slot is claimable, oldest due
// first, at most schedFlushBatch of them; the rest roll to the next tick.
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
	if !s.reserve(ev.key()) {
		return false
	}
	return s.enqueue(ev)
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
	s.stops[id] = s.afterFunc(d, func() {
		s.mu.Lock()
		delete(s.stops, id)
		closed := s.closed
		s.mu.Unlock()
		if !closed {
			s.enqueue(ev)
		}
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
	select {
	case s.ch <- ev:
		return true
	default:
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
	s.release(ev.key())
	switch ev.kind {
	case schedFlush:
		n.handleFlush(ctx, ev)
	case schedRetry:
		n.handleDecisionRetry(ctx, ev)
	case schedRepair:
		n.handleBoundRepair(ctx, ev.owner)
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

// lazyTZRefresh starts a bounded background zone fetch when a drained read finds an owner with quiet
// hours whose last attempt for the current Slack id is older than a day (or was never made). The fetch
// is RefreshUserTZ(.., false), which re-checks the cadence itself and is single-flight per user, so
// repeated reads add no fetches; the owner's zone is then right for the window the next read
// computes. It never delays the drained event.
func (n *Notifier) lazyTZRefresh(userID uuid.UUID, row store.GetSlackNotifyContextRow) {
	if !row.QuietStart.Valid || !row.QuietEnd.Valid || !row.SlackResolvedID.Valid || row.SlackResolvedID.String == "" || !row.SlackLinkConfirmedAt.Valid {
		return
	}
	if row.SlackTzFetchedAt.Valid && row.SlackTzForID.Valid && row.SlackTzForID.String == row.SlackResolvedID.String &&
		n.now().Sub(row.SlackTzFetchedAt.Time) < tzRefreshEvery {
		return
	}
	if _, running := n.lazyTZ.LoadOrStore(userID, struct{}{}); running {
		return
	}
	go func() {
		defer n.lazyTZ.Delete(userID)
		ctx, cancel := context.WithTimeout(context.Background(), tzLazyTimeout)
		defer cancel()
		if err := n.RefreshUserTZ(ctx, userID, false); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			n.logf("refresh slack time zone (lazy)", err)
		}
	}()
}
