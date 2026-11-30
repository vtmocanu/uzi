package slacksvc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The live run card writer (PRD #4845 module 4): the only code that posts, edits or replaces a
// run's root once a card source is set. One goroutine, started by Notifier.Run, serves a dirty set
// of run ids (one entry per run, carrying no content). Every pass re-reads the run, so any number
// of marks collapse into the latest state.
//
//   - Priority: decision > terminal > status > telemetry, then the run whose last write is oldest.
//   - Telemetry marks wait until 20 s after the run's last card write (the floor).
//   - Reads: every RunCard read takes a permit from a rolling window of 100 a minute, taken
//     immediately before the read (a pass that stops earlier spends none), so the read rate is
//     bounded whatever the mark rate.
//   - Limits: a denied or failed run keeps its entry with a not-before time (the budget's next
//     token, a 429's Retry-After, or a backoff of 30 s doubling to 5 min). Nothing sleeps on a
//     limit and nothing here blocks the notifier drain.
//   - Forced redraw (PRD #4846): a press on a card control marks the run with MarkDecisionForced,
//     and the next pass edits the card even when its render equals the recorded fingerprint. The
//     force stays on the entry through every retry and is dropped only by a pass whose edit was
//     recorded and that no later forced mark overtook (cardWriter.finish).
//   - Hand-off: after a root is created or replaced the writer enqueues a reconcile (PRD
//     D32), so the drain re-posts only the open gate, question or pending close into the new
//     thread (park, publication and terminal replies dropped before the root exists are the
//     accepted O6 edge); after any write or skip it
//     checks the thread work (a missing decision, a pending gate close) and enqueues a
//     threadReconcile event for the drain when there is some.

const (
	cardTelemetryFloor = 20 * time.Second
	cardReadWindow     = time.Minute
	cardReadsPerWindow = 100
	cardBackoffMin     = 30 * time.Second
	cardBackoffMax     = 5 * time.Minute
	// cardMemoMax bounds the writer's per-run memos (last write, excluded, wake keys).
	cardMemoMax = 4096
	// cardLinkRunsTimeout bounds the store reads of OnLinkConfirmed.
	cardLinkRunsTimeout = 15 * time.Second
	// cardQueueRetry is how soon a run is looked at again after the drain queue refused one of
	// its events.
	cardQueueRetry = 5 * time.Second
	// cardSweepEvery is the reconcile sweep period; each sweep claims at most 100 anchors
	// (ClaimSlackCardSweep). A full sweep can mark enough runs to use the whole
	// cardReadsPerWindow (100 per minute), so urgent marks arriving meanwhile may wait for the
	// next read window.
	cardSweepEvery = time.Minute
	// cardSweepTimeout bounds the one store call of a sweep.
	cardSweepTimeout = 30 * time.Second
)

var (
	_ CardStore      = (*store.Queries)(nil)
	_ CardSweepStore = (*store.Queries)(nil)
)

// CardSweepStore is the reconcile sweep's claim query. It is its own interface, discovered on the
// NotifierStore like CardStore, so a store without it keeps the card writer on and only runs no sweep.
type CardSweepStore interface {
	ClaimSlackCardSweep(ctx context.Context, excludedKinds []string) ([]store.ClaimSlackCardSweepRow, error)
}

// CardStore is the card bookkeeping slice of the store. *store.Queries satisfies it; the notifier
// discovers it on its NotifierStore, and the card writer stays off when the store lacks it.
type CardStore interface {
	RecordSlackCardRender(ctx context.Context, arg store.RecordSlackCardRenderParams) (store.SlackRunMessage, error)
	RecordSlackCardCheck(ctx context.Context, arg store.RecordSlackCardCheckParams) (store.SlackRunMessage, error)
	SetSlackGateClosePendingIf(ctx context.Context, arg store.SetSlackGateClosePendingIfParams) (store.SlackRunMessage, error)
	// ClearSlackGateClosePendingIf clears only the pending flag of the gate a close was marked for;
	// ResetSlackGateForRepost clears a pending-close gate that can no longer be edited back to open.
	// pgx.ErrNoRows = the gate moved on, the flag is clear, or the anchor moved.
	ClearSlackGateClosePendingIf(ctx context.Context, arg store.ClearSlackGateClosePendingIfParams) (store.SlackRunMessage, error)
	ResetSlackGateForRepost(ctx context.Context, arg store.ResetSlackGateForRepostParams) (store.SlackRunMessage, error)
	ListSlackCardRunsForUser(ctx context.Context, arg store.ListSlackCardRunsForUserParams) ([]uuid.UUID, error)
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
}

// cardExcludedKind reports whether a run kind never gets a card: chat has its own surface, a
// cross_check child reports on its parent, and judge and self_improve runs are not user-facing.
func cardExcludedKind(kind string) bool {
	switch kind {
	case runkind.Chat, runkind.CrossCheck, runkind.Judge, runkind.SelfImprove:
		return true
	}
	return false
}

// cardExcludedKinds is cardExcludedKind as the list the user-run query takes.
func cardExcludedKinds() []string {
	return []string{runkind.Chat, runkind.CrossCheck, runkind.Judge, runkind.SelfImprove}
}

// cardActive reports whether the live card is on: a source is set and the store has the card
// bookkeeping. While it is, the drain never posts or edits a root.
func (n *Notifier) cardActive() bool {
	return n.cardStore != nil && n.runCardSource() != nil
}

// cardEventPrio is the priority of the mark a state event leaves for the writer.
func cardEventPrio(status string) Priority {
	if isTerminalStatus(status) {
		return PriorityTerminal
	}
	return PriorityStatus
}

// markCard marks a run dirty at prio. It carries no content, takes one short lock and never
// blocks, so it is safe on every hot path (PublishState, PublishMessage). A no-op while the card
// is off, and for a run kind that never gets a card.
func (n *Notifier) markCard(runID uuid.UUID, prio Priority) {
	if !n.cardActive() {
		return
	}
	n.cards.mark(runID, prio)
}

// markCardAfter marks a run dirty at prio but not before at (zero: after the minimum backoff),
// whether or not the run already has an entry.
func (n *Notifier) markCardAfter(runID uuid.UUID, prio Priority, at time.Time) {
	if !n.cardActive() {
		return
	}
	if at.IsZero() {
		at = n.cards.now().Add(cardBackoffMin)
	}
	n.cards.hold(runID, prio, at)
}

// MarkDecision marks a run for an immediate decision-priority card refresh: the owner resolved a
// gate or answered a question from Slack. It never blocks.
func (n *Notifier) MarkDecision(runID uuid.UUID) { n.markCard(runID, PriorityDecision) }

// MarkDecisionForced is MarkDecision for a press on the card itself (PRD #4846): the owner pressed
// a control, so the message on screen may differ from what Slack was last told even when the
// render equals the recorded fingerprint (an edit Slack accepted whose bookkeeping was lost, or a
// stale card the press proved stale). The next pass edits the card instead of recording a check,
// and the force stays on the entry until an edit was recorded (see cardWriter.finish). It never
// blocks, and is a no-op while the card is off or for a run kind that never gets a card.
func (n *Notifier) MarkDecisionForced(runID uuid.UUID) {
	if !n.cardActive() {
		return
	}
	n.cards.markEntry(runID, PriorityDecision, true)
}

// WakeAt arms a one-shot immediate mark for runID at t, keyed by an identity the caller supplies
// (a deadline value, say). A key that is armed or already consumed is not armed again.
func (n *Notifier) WakeAt(runID uuid.UUID, t time.Time, key string) {
	if !n.cardActive() {
		return
	}
	n.cards.wakeAt(runID, t, key)
}

// OnLinkConfirmed is the Linker's link-confirmed hook: the user behind slackID may have runs that
// were waiting on a deliverable DM (a gate or question, say), so every non-terminal card-eligible
// run of theirs is marked immediate and the writer gives each its card. It does its own bounded
// store reads and returns; the Linker calls it off the inbound path.
func (n *Notifier) OnLinkConfirmed(slackID string) {
	if !n.cardActive() || slackID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cardLinkRunsTimeout)
	defer cancel()
	user, err := n.cardStore.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("resolve linked user", err)
		}
		return
	}
	n.cards.clearUndeliverable(user.ID)
	// The query returns one page at a time (keyset by run id): read pages until one is empty, so an
	// older run awaiting a decision is never skipped behind a long list. The dirty set has no bound
	// of its own, so every run is marked. The loop ends on an empty page, on a page that does not
	// advance, or when the context's deadline fails a read.
	var after uuid.UUID
	for {
		ids, err := n.cardStore.ListSlackCardRunsForUser(ctx, store.ListSlackCardRunsForUserParams{
			UserID: user.ID, ExcludedKinds: cardExcludedKinds(), AfterID: after,
		})
		if err != nil {
			n.logf("list linked user's runs", err)
			return
		}
		if len(ids) == 0 || bytes.Compare(ids[len(ids)-1][:], after[:]) <= 0 {
			return
		}
		for _, id := range ids {
			n.cards.markNow(id, PriorityStatus)
		}
		after = ids[len(ids)-1]
	}
}

// nextAdmission is when the poster's admission budget will next admit a write at prio, or zero
// when the poster does not say.
func (n *Notifier) nextAdmission(prio Priority) time.Time {
	if h, ok := n.poster.(interface {
		NextAdmission(method string, prio Priority) time.Time
	}); ok {
		return h.NextAdmission(MethodChatUpdate, prio)
	}
	return time.Time{}
}

// permanentEditError reports whether a failed edit can never succeed (the message or channel is
// gone), so retrying it forever would only burn budget.
func permanentEditError(err error) bool {
	msg := err.Error()
	for _, code := range []string{"message_not_found", "channel_not_found", "cant_update_message", "edit_window_closed", "is_archived"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

// cardMark is one run's dirty entry. gen counts marks, so a write that finishes can tell whether
// another mark landed meanwhile (then the entry stays).
type cardMark struct {
	prio Priority
	// pend is the strongest priority of the marks received since the entry was last picked: when
	// a write ends with the entry still dirty, only these marks are left to serve.
	pend      Priority
	gen       uint64
	notBefore time.Time
	// holdUntil is a not-before that survives a mark landing mid-write (a retry the caller paced).
	holdUntil time.Time
	fails     int
	// force makes the next pass edit the card even when its render equals the recorded fingerprint
	// (MarkDecisionForced). forceGen is the gen of the newest forced mark: a pass that was picked at
	// gen g clears the force only when its edit was recorded and forceGen <= g, so a forced mark
	// that landed mid-pass is served by the next pass. Every other exit keeps the force.
	force    bool
	forceGen uint64
}

// gateCloseWakePrefix keys the WakeAt that retries a gate close; its wake marks at decision priority.
const gateCloseWakePrefix = "gate-close@"

type wakeKey struct {
	run uuid.UUID
	key string
}

type wakeEntry struct {
	wakeKey
	at time.Time
}

type gateCloseState struct {
	fails   int
	retryAt time.Time
}

type cardWriter struct {
	n   *Notifier
	now func() time.Time

	mu        sync.Mutex
	dirty     map[uuid.UUID]*cardMark
	lastWrite map[uuid.UUID]time.Time
	excluded  map[uuid.UUID]struct{}
	reads     []time.Time
	wakes     []wakeEntry
	wakeKeys  map[wakeKey]struct{} // armed or consumed
	// editNotBefore is the method-wide not-before a 429 on chat.update set.
	editNotBefore time.Time
	// undeliverable is, per owner, until when a pass that found them undeliverable is not repeated
	// (OnLinkConfirmed clears it). The runs of such an owner are retried at that time, not dropped.
	undeliverable map[uuid.UUID]time.Time
	// linkGen is, per owner, a counter clearUndeliverable bumps: a pass that read the owner as
	// undeliverable records it only when the counter did not move since before its verifier call.
	linkGen map[uuid.UUID]uint64
	// gateClose is, per run, the failed gate closes in a row and when the close may next be tried.
	// It is kept apart from the run's dirty entry, so a backed-off close never delays another mark.
	gateClose map[uuid.UUID]gateCloseState
	// firstRoots is, per run, a first root Slack accepted whose anchor insert failed with an
	// unknown outcome. A retry binds it instead of posting a second root (see rootMemo).
	firstRoots map[uuid.UUID]rootMemo
	// fingerprint is cardFingerprint; a test replaces it.
	fingerprint func(string, []slack.Block) string

	// sweepAt is when the next reconcile sweep is due (zero: at once). Touched only by run.
	sweepAt time.Time

	wake       chan struct{}
	noPlan     atomic.Bool
	noPlanOnce sync.Once
}

func newCardWriter(n *Notifier) *cardWriter {
	return &cardWriter{
		n: n, now: time.Now,
		dirty:     make(map[uuid.UUID]*cardMark),
		lastWrite: make(map[uuid.UUID]time.Time),
		excluded:  make(map[uuid.UUID]struct{}),
		wakeKeys:  make(map[wakeKey]struct{}),
		wake:      make(chan struct{}, 1),

		undeliverable: make(map[uuid.UUID]time.Time),
		linkGen:       make(map[uuid.UUID]uint64),
		gateClose:     make(map[uuid.UUID]gateCloseState),
		firstRoots:    make(map[uuid.UUID]rootMemo),
		fingerprint:   cardFingerprint,
	}
}

func (w *cardWriter) signal() {
	select {
	case w.wake <- struct{}{}:
	default: // a full channel is fine: the dirty set holds the mark
	}
}

// mark records a mark; a mark of a higher priority than the entry's makes it due at once.
func (w *cardWriter) mark(runID uuid.UUID, prio Priority) { w.markEntry(runID, prio, false) }

// markEntry is mark, and with force it also pins the entry to an edit: forceGen is the gen this
// mark bumped the entry to, taken under the same lock, so finish can tell a force that was already
// served by the pass in flight from one that landed after it was picked.
func (w *cardWriter) markEntry(runID uuid.UUID, prio Priority, force bool) {
	w.mu.Lock()
	if _, ex := w.excluded[runID]; ex {
		w.mu.Unlock()
		return
	}
	e := w.dirty[runID]
	if e == nil {
		e = &cardMark{}
		w.dirty[runID] = e
	}
	e.gen++
	e.pend = max(e.pend, prio)
	if prio > e.prio {
		// A higher priority may be admitted where the entry's last attempt was denied.
		e.prio = prio
		e.notBefore, e.fails = time.Time{}, 0
	}
	if force {
		e.force, e.forceGen = true, e.gen
	}
	w.mu.Unlock()
	w.signal()
}

// markNow is mark that also makes an existing entry due at once: a retry waiting out the
// undeliverable memo must not outlast the link confirmation that lifted it.
func (w *cardWriter) markNow(runID uuid.UUID, prio Priority) {
	w.mark(runID, prio)
	w.mu.Lock()
	if e := w.dirty[runID]; e != nil {
		e.notBefore, e.fails = time.Time{}, 0
	}
	w.mu.Unlock()
}

// hold marks a run dirty at prio and keeps it from being served before at, even when it already
// has an entry or a mark lands mid-write.
func (w *cardWriter) hold(runID uuid.UUID, prio Priority, at time.Time) {
	w.mu.Lock()
	if _, ex := w.excluded[runID]; ex {
		w.mu.Unlock()
		return
	}
	e := w.dirty[runID]
	if e == nil {
		e = &cardMark{}
		w.dirty[runID] = e
	}
	e.gen++
	e.pend = max(e.pend, prio)
	e.prio = max(e.prio, prio)
	if at.After(e.holdUntil) {
		e.holdUntil = at
	}
	w.mu.Unlock()
	w.signal()
}

func (w *cardWriter) wakeAt(runID uuid.UUID, t time.Time, key string) {
	k := wakeKey{runID, key}
	w.mu.Lock()
	if _, seen := w.wakeKeys[k]; seen {
		w.mu.Unlock()
		return
	}
	if len(w.wakeKeys) >= cardMemoMax {
		clear(w.wakeKeys) // loses only the not-re-armed guarantee of old keys
	}
	w.wakeKeys[k] = struct{}{}
	w.wakes = append(w.wakes, wakeEntry{k, t})
	w.mu.Unlock()
	w.signal()
}

// promoteWakes turns the wakes due at now into immediate marks and returns the earliest one left.
func (w *cardWriter) promoteWakes(now time.Time) (next time.Time) {
	w.mu.Lock()
	var due []wakeKey
	keep := w.wakes[:0]
	for _, e := range w.wakes {
		if e.at.After(now) {
			keep = append(keep, e)
			if next.IsZero() || e.at.Before(next) {
				next = e.at
			}
			continue
		}
		due = append(due, e.wakeKey)
	}
	w.wakes = keep
	w.mu.Unlock()
	for _, k := range due {
		prio := PriorityStatus
		if strings.HasPrefix(k.key, gateCloseWakePrefix) {
			prio = PriorityDecision // the close is a decision-priority edit: a status-starved budget must not strand it
		}
		w.mark(k.run, prio)
	}
	return next
}

// takeRead takes one RunCard read permit from the rolling window; when none is free, at is when
// the oldest one expires.
func (w *cardWriter) takeRead(now time.Time) (at time.Time, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cut := now.Add(-cardReadWindow)
	i := 0
	for i < len(w.reads) && !w.reads[i].After(cut) {
		i++
	}
	w.reads = w.reads[i:]
	if len(w.reads) >= cardReadsPerWindow {
		return w.reads[0].Add(cardReadWindow), false
	}
	w.reads = append(w.reads, now)
	return time.Time{}, true
}

// rootMemo is the coordinates of a first root Slack accepted, with the render metadata of what that
// message shows (it may be older than the run's current render when the retry comes). The message
// is never deleted on an unknown insert outcome: the row may have committed, and a delete would
// orphan a live anchor.
type rootMemo struct {
	channel, ts string
	meta        cardMeta
}

// rememberFirstRoot memoes a posted first root, bounded by cardMemoMax (one arbitrary eviction per
// write; an evicted memo only costs a second root on a later retry, the pre-memo behaviour).
func (w *cardWriter) rememberFirstRoot(runID uuid.UUID, m rootMemo) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.firstRoots[runID]; !ok && len(w.firstRoots) >= cardMemoMax {
		for id := range w.firstRoots {
			delete(w.firstRoots, id)
			break
		}
	}
	w.firstRoots[runID] = m
}

func (w *cardWriter) firstRootMemo(runID uuid.UUID) (rootMemo, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m, ok := w.firstRoots[runID]
	return m, ok
}

func (w *cardWriter) forgetFirstRoot(runID uuid.UUID) {
	w.mu.Lock()
	delete(w.firstRoots, runID)
	w.mu.Unlock()
}

// undeliverableUntil reports until when the owner is memoed undeliverable, if they are.
func (w *cardWriter) undeliverableUntil(userID uuid.UUID, now time.Time) (until time.Time, memoed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	until = w.undeliverable[userID]
	return until, until.After(now)
}

// linkGeneration is the owner's counter, to be read before the verifier call.
func (w *cardWriter) linkGeneration(userID uuid.UUID) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.linkGen[userID]
}

// setUndeliverable memoes the owner until the given time, unless a link confirmation cleared the
// memo since gen was read (the verdict it rests on may be stale). It reports whether it was set.
func (w *cardWriter) setUndeliverable(userID uuid.UUID, until time.Time, gen uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.linkGen[userID] != gen {
		return false
	}
	if len(w.undeliverable) >= cardMemoMax {
		clear(w.undeliverable)
	}
	w.undeliverable[userID] = until
	return true
}

func (w *cardWriter) clearUndeliverable(userID uuid.UUID) {
	w.mu.Lock()
	delete(w.undeliverable, userID)
	if _, ok := w.linkGen[userID]; !ok && len(w.linkGen) >= cardMemoMax {
		clear(w.linkGen) // a cleared counter only risks one skipped memo, which costs a verifier call
	}
	w.linkGen[userID]++
	w.mu.Unlock()
}

// gateCloseRetryAt is when a failed gate close is tried again: not before the admission budget's
// next token (admit, or zero), and not sooner than a backoff that doubles with each failure. It
// records that time for gateCloseWaiting.
func (w *cardWriter) gateCloseRetryAt(runID uuid.UUID, admit time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.gateClose[runID]; !ok && len(w.gateClose) >= cardMemoMax {
		clear(w.gateClose)
	}
	st := w.gateClose[runID]
	st.fails++
	at := w.now().Add(backoffFor(st.fails))
	if admit.After(at) {
		at = admit
	}
	st.retryAt = at
	w.gateClose[runID] = st
	return at
}

// gateCloseWaiting reports whether a failed close of the run is still backing off.
func (w *cardWriter) gateCloseWaiting(runID uuid.UUID, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.gateClose[runID].retryAt.After(now)
}

func (w *cardWriter) gateCloseDone(runID uuid.UUID) {
	w.mu.Lock()
	delete(w.gateClose, runID)
	w.mu.Unlock()
}

func (w *cardWriter) exclude(runID uuid.UUID) {
	w.mu.Lock()
	if len(w.excluded) >= cardMemoMax {
		clear(w.excluded)
	}
	w.excluded[runID] = struct{}{}
	delete(w.lastWrite, runID)
	w.mu.Unlock()
}

func (w *cardWriter) setLastWrite(runID uuid.UUID, at time.Time) {
	w.mu.Lock()
	if _, ok := w.lastWrite[runID]; !ok && len(w.lastWrite) >= cardMemoMax {
		for id := range w.lastWrite { // eviction only costs a telemetry floor
			delete(w.lastWrite, id)
			break
		}
	}
	w.lastWrite[runID] = at
	w.mu.Unlock()
}

func (w *cardWriter) forgetLastWrite(runID uuid.UUID) {
	w.mu.Lock()
	delete(w.lastWrite, runID)
	w.mu.Unlock()
}

// cardResult is how one run's pass ended: done, or retry at a time (zero with backoff: the
// failure backoff). edited is set only by a pass that edited the card and recorded the render; it
// is what lets finish drop a forced mark's force.
type cardResult struct {
	retry   bool
	at      time.Time
	backoff bool
	edited  bool
}

func cardFail() cardResult { return cardResult{retry: true, backoff: true} }

func backoffFor(fails int) time.Duration {
	d := cardBackoffMin
	for i := 1; i < fails && d < cardBackoffMax; i++ {
		d *= 2
	}
	return min(d, cardBackoffMax)
}

// pick selects the next due entry: highest priority, then the oldest last write. next is the
// earliest time an entry not yet due becomes due. force is the entry's force at the pick: the
// pass it starts must edit the card whatever the fingerprint says.
func (w *cardWriter) pick(now time.Time) (runID uuid.UUID, prio Priority, gen uint64, force, found bool, next time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var bestLast time.Time
	for id, e := range w.dirty {
		due := e.notBefore
		if e.holdUntil.After(due) {
			due = e.holdUntil
		}
		if e.prio == PriorityTelemetry {
			if lw, ok := w.lastWrite[id]; ok {
				if f := lw.Add(cardTelemetryFloor); f.After(due) {
					due = f
				}
			}
		}
		if due.After(now) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		lw, written := w.lastWrite[id]
		if !written {
			lw = now // never written (or forgotten) counts as just written: it must not win every tie
		}
		if !found || e.prio > prio || (e.prio == prio && lw.Before(bestLast)) {
			runID, prio, gen, force, found, bestLast = id, e.prio, e.gen, e.force, true, lw
		}
	}
	if found {
		w.dirty[runID].pend = 0 // from here on, pend holds only the marks this serve did not see
	}
	return runID, prio, gen, force, found, next
}

// finish settles the entry after a pass that was picked at gen. A pass that ended without a retry
// drops the entry when no mark landed meanwhile (its force goes with it: the pass had nothing to
// edit, or posted a fresh root); otherwise the entry stays for the marks that landed. The force is
// cleared only by a pass whose edit was recorded (res.edited) and only when no forced mark landed
// after the pick (forceGen <= gen). Every retry (a backoff, a 429, a denied admission, the
// undeliverable memo) keeps it, so the retry edits too.
func (w *cardWriter) finish(runID uuid.UUID, gen uint64, res cardResult, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.dirty[runID]
	if e == nil {
		return
	}
	if !res.retry {
		if e.gen == gen {
			delete(w.dirty, runID)
		} else { // a mark landed mid-write: the entry stays, ready now, at the strength of those marks only
			e.notBefore, e.fails = time.Time{}, 0
			e.prio, e.pend = e.pend, 0
			if res.edited && e.forceGen <= gen {
				e.force = false
			}
		}
		return
	}
	e.prio = max(e.prio, e.pend)
	e.pend = 0
	at := res.at
	if res.backoff {
		e.fails++
		at = now.Add(backoffFor(e.fails))
	}
	if at.After(e.notBefore) {
		e.notBefore = at
	}
}

// pass serves at most one due run. It reports whether it did, and when to look again.
func (w *cardWriter) pass(ctx context.Context) (processed bool, next time.Time) {
	now := w.now()
	wakeNext := w.promoteWakes(now)
	runID, prio, gen, force, found, next := w.pick(now)
	if !wakeNext.IsZero() && (next.IsZero() || wakeNext.Before(next)) {
		next = wakeNext
	}
	if !found {
		return false, next
	}
	res := w.n.writeCard(ctx, runID, prio, force)
	w.finish(runID, gen, res, w.now())
	return true, next
}

// sweepIfDue runs the reconcile sweep when it is due and returns when the next one is. A store
// without the claim query (or a card that is off) never sweeps and reports a zero time.
func (w *cardWriter) sweepIfDue(ctx context.Context) time.Time {
	if _, ok := w.n.store.(CardSweepStore); !ok || !w.n.cardActive() {
		return time.Time{}
	}
	now := w.now()
	if !now.Before(w.sweepAt) {
		w.n.sweepCards(ctx)
		w.sweepAt = now.Add(cardSweepEvery)
	}
	return w.sweepAt
}

// sweepCards is one reconcile sweep (PRD #4845 module 4): claim the anchors that may have missed
// an event or a restart and only mark them. A card candidate (or an invalidated anchor) is marked
// for the writer, at terminal priority when the run is terminal, at status priority when the
// rendered status or health differs from the run's (or the anchor is invalidated), and at telemetry
// priority otherwise, so telemetry-only drift keeps the writer's per-run floor; an
// anchor with thread work (a missing decision, a pending gate close) is also handed to the drain
// as a threadReconcile event, whether or not it was card-marked, and that event never edits the
// root. A failed claim is logged and the next tick tries again, so the sweep never blocks and
// never retries in a loop.
func (n *Notifier) sweepCards(ctx context.Context) {
	ss, ok := n.store.(CardSweepStore)
	if !ok {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, cardSweepTimeout)
	defer cancel()
	rows, err := ss.ClaimSlackCardSweep(cctx, cardExcludedKinds())
	if err != nil {
		if ctx.Err() == nil {
			n.logf("card sweep claim", err)
		}
		return
	}
	for _, r := range rows {
		if r.NeedsCard || r.Invalidated {
			prio := cardEventPrio(r.Status)
			if prio == PriorityStatus && !r.StatusChanged && !r.Invalidated {
				prio = PriorityTelemetry
			}
			n.cards.mark(r.RunID, prio)
		}
		if r.NeedsThread {
			// Independent of the card mark: a refused root edit or a denied read permit makes
			// writeCard return before cardThreadWork, which would starve a missing gate or question.
			n.enqueueReconcile(r.RunID)
		}
	}
}

// run is the writer goroutine: sweep when due, serve due runs, then sleep until a mark, a timer,
// the next sweep or ctx.
func (w *cardWriter) run(ctx context.Context) {
	for ctx.Err() == nil {
		sweepNext := w.sweepIfDue(ctx)
		processed, next := w.pass(ctx)
		if processed {
			continue
		}
		if !sweepNext.IsZero() && (next.IsZero() || sweepNext.Before(next)) {
			next = sweepNext
		}
		var timer *time.Timer
		var fire <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(max(next.Sub(w.now()), time.Millisecond))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
		case <-w.wake:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// cardNonce is the per-write suffix of the plan block id.
func cardNonce() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0"
	}
	return hex.EncodeToString(b[:])
}

func hasPlanBlock(blocks []slack.Block) bool {
	for _, b := range blocks {
		if _, ok := b.(planBlock); ok {
			return true
		}
	}
	return false
}

func isInvalidBlocks(err error) bool { return strings.Contains(err.Error(), "invalid_blocks") }

// renderCard builds the card for a view: its blocks, the fallback text and the fingerprint.
func (w *cardWriter) renderCard(v cardView, base string) (blocks []slack.Block, fallback, fp string) {
	v.planFallback = v.planFallback || w.noPlan.Load()
	blocks, fallback = cardBlocks(v, base, cardNonce)
	return blocks, fallback, w.fingerprint(fallback, blocks)
}

// writeCard serves one run's mark: it reads the run, renders its card and makes the one write the
// anchor needs (see the file comment). prio is the strongest priority of the marks it serves. With
// force the equal-fingerprint shortcut is skipped: a card on a live anchor is always edited.
func (n *Notifier) writeCard(ctx context.Context, runID uuid.UUID, prio Priority, force bool) cardResult {
	w := n.cards
	src := n.runCardSource()
	if src == nil || n.cardStore == nil {
		return cardResult{} // the card was switched off: nothing to do
	}

	// The run context first: its last_seq is the card_seq, so an event landing before RunCard
	// reads leaves last_seq above card_seq and the next sweep re-checks the card.
	rc, err := n.store.GetSlackRunContext(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		w.exclude(runID) // repo-less (chat, judge, job) or gone: never carded
		return cardResult{}
	}
	if err != nil {
		n.logf("card: load run context", err)
		return cardFail()
	}
	if cardExcludedKind(rc.Kind) {
		w.exclude(runID)
		return cardResult{}
	}
	cardSeq := int64(rc.LastSeq)

	// An owner found undeliverable stays so for a backoff, so their marks cost no verifier call;
	// OnLinkConfirmed lifts it. A live run's mark is retried when the memo expires, never dropped:
	// the owner may become deliverable with nothing to re-mark the run (slack_notify re-enabled), so
	// suppression lasts at most one backoff. A terminal run is dropped: it gets no first card late.
	if until, memoed := w.undeliverableUntil(rc.UserID, w.now()); memoed {
		if isTerminalStatus(rc.Status) {
			return cardResult{}
		}
		return cardResult{retry: true, at: until}
	}
	// A telemetry mark never changes a final card, so one on a finalized anchor is dropped before
	// anything outbound: VerifiedDM can open a DM (after a restart or a cache eviction), and a card
	// that is already final must not cost a Slack call.
	if prio == PriorityTelemetry {
		if a, err := n.store.GetSlackRunMessage(ctx, runID); err == nil && a.CardFinalAt.Valid {
			w.forgetLastWrite(runID)
			return cardResult{}
		}
	}
	gen := w.linkGeneration(rc.UserID)
	channel, slackID, verdict := n.verifier.VerifiedDM(ctx, rc.UserID)
	switch verdict {
	case VerdictMatch:
	case VerdictUndeliverable: // unlinked, opted out or deactivated: nothing may be sent
		if isTerminalStatus(rc.Status) {
			return cardResult{}
		}
		until := w.now().Add(cardBackoffMin)
		if !w.setUndeliverable(rc.UserID, until, gen) {
			return cardResult{retry: true, at: w.now()} // the owner was just linked: look again
		}
		return cardResult{retry: true, at: until}
	default:
		return cardFail()
	}

	anchor, err := n.store.GetSlackRunMessage(ctx, runID)
	hasAnchor := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		n.logf("card: load anchor", err)
		return cardFail()
	}
	// A memoed first root whose insert reply was lost: the anchor is now there. An exact coordinate
	// match means the insert committed, so the root is ours and its thread work was never handed
	// over. Any other anchor proves nothing about ours (it may have committed and been swapped
	// since), so the memo is forgotten and the message is left alone.
	if memo, ok := w.firstRootMemo(runID); ok && hasAnchor {
		w.forgetFirstRoot(runID)
		if anchor.ChannelID == memo.channel && anchor.RootTs == memo.ts {
			n.afterRootMoved(rc)
		}
	}
	if hasAnchor && anchor.CardFinalAt.Valid && prio == PriorityTelemetry {
		w.forgetLastWrite(runID) // the final card is out: telemetry no longer changes it
		return cardResult{}
	}
	// A 429 on chat.update defers every edit; creation (chat.postMessage) is unaffected.
	w.mu.Lock()
	editBlock := w.editNotBefore
	w.mu.Unlock()
	if hasAnchor && w.now().Before(editBlock) && n.verifier.Check(channel, anchor) == VerdictMatch {
		return cardResult{retry: true, at: editBlock}
	}

	// The permit is taken here, right before the read it pays for.
	if at, ok := w.takeRead(w.now()); !ok {
		return cardResult{retry: true, at: at}
	}
	dto, readAt, err := src.RunCard(ctx, rc.UserID, runID)
	if err != nil {
		n.logf("card: read run", err)
		return cardFail()
	}
	pp := n.publicationParkOf(ctx, rc)
	base, _ := n.baseURL(ctx)
	view := projectCard(dto, rc, pp, readAt)
	view.Controls = cardControlsOf(rc, dto, readAt, cardControlConfig{runTimeout: n.runTimeout, runWallCeiling: n.runWallCeiling})
	blocks, fallback, fp := w.renderCard(view, base)
	meta := &cardMeta{fingerprint: fp, seq: cardSeq, status: rc.Status + "|" + rc.Health, final: view.Terminal}
	render := func() (string, []slack.Block) { return fallback, blocks }
	// Slack refused the plan block (invalid_blocks): render the plan as a bullet list from now on,
	// for the life of the process, and let the caller retry once with the new render.
	meta.replan = func() (string, []slack.Block) {
		w.noPlanOnce.Do(func() {
			n.logger.Warn("slack card: plan blocks rejected by Slack (invalid_blocks); rendering plans as lists from now on")
		})
		w.noPlan.Store(true)
		blocks, fallback, fp = w.renderCard(view, base)
		meta.fingerprint = fp
		return fallback, blocks
	}
	w.setLastWrite(runID, w.now())

	switch {
	case !hasAnchor:
		if memo, ok := w.firstRootMemo(runID); ok {
			// Slack accepted this root earlier and only its anchor insert failed. Bind it, on the
			// same verified DM, instead of posting a second root; any other DM drops the memo (the
			// old message stays: its insert outcome was unknown).
			if memo.channel != channel {
				w.forgetFirstRoot(runID)
			} else {
				return n.bindMemoedRoot(ctx, rc, memo)
			}
		}
		_, recorded, st := n.postFirstRootCard(ctx, rc, fallback, blocks, " (card)", meta, dmRef{channel, slackID})
		if st != stepOK {
			return cardFail()
		}
		if !recorded {
			return cardFail() // posted, anchor insert failed: the memo binds it on the retry
		}
		n.afterRootMoved(rc)
		return cardResult{}

	case n.verifier.Check(channel, anchor) == VerdictMismatch:
		_, ok := n.replaceAnchorCard(ctx, rc, anchor, render, meta, dmRef{channel, slackID})
		if !ok {
			return cardFail()
		}
		n.afterRootMoved(rc)
		return cardResult{}
	}

	// A live anchor on the verified DM: an equal fingerprint makes no call, unless a press forced the
	// pass (the message on screen may not be the one the fingerprint says Slack holds).
	var current store.SlackRunMessage
	edited := false
	// An empty fingerprint (a render that could not be hashed) never matches: the card is written.
	if !force && fp != "" && anchor.CardFingerprint.Valid && anchor.CardFingerprint.String == fp {
		row, err := n.cardStore.RecordSlackCardCheck(ctx, store.RecordSlackCardCheckParams{
			CardSeq: pgtype.Int8{Int64: meta.seq, Valid: true}, CardRenderedStatus: pgconv.Text(meta.status), Final: meta.final,
			RunID: runID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
		})
		if err != nil {
			return n.cardRecordFailed("record card check", err)
		}
		current = row
	} else {
		editPrio := prio
		switch {
		case view.Terminal && editPrio < PriorityTerminal:
			editPrio = PriorityTerminal
		case editPrio == 0:
			editPrio = PriorityStatus
		}
		for attempt := 0; ; attempt++ {
			st, err := n.sendAnchoredCard(ctx, rc, &anchor, render, meta, func(ch string) error {
				return n.poster.UpdateBlocks(WithSlackPriority(ctx, editPrio), ch, anchor.RootTs, fallback, blocks)
			})
			if st == stepMoved {
				n.afterRootMoved(rc)
				return cardResult{}
			}
			if st == stepStop {
				return cardFail()
			}
			if err == nil {
				break
			}
			if attempt == 0 && isInvalidBlocks(err) && hasPlanBlock(blocks) {
				meta.replan() // retried once, through the same admission
				continue
			}
			return n.cardEditFailed(err, editPrio)
		}
		row, err := n.cardStore.RecordSlackCardRender(ctx, store.RecordSlackCardRenderParams{
			CardFingerprint: pgconv.TextOrNull(meta.fingerprint), CardSeq: pgtype.Int8{Int64: meta.seq, Valid: true},
			CardRenderedStatus: pgconv.Text(meta.status), Final: meta.final,
			RunID: runID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
		})
		if err != nil {
			return n.cardRecordFailed("record card render", err)
		}
		current = row
		edited = true
	}
	w.setLastWrite(runID, w.now())
	if meta.final {
		w.forgetLastWrite(runID)
	}
	n.cardThreadWork(ctx, rc, current)
	return cardResult{edited: edited}
}

// bindMemoedRoot inserts the anchor for a first root Slack already accepted. An insert that finds
// an anchor already there fails the pass: the next pass reads that anchor and the memo's adoption
// rule settles it (exact match: ours committed; any other anchor proves nothing about ours, so the memo is forgotten and the message is never deleted). An
// insert that fails again keeps the memo and retries. The anchor is stamped with the render the
// message was posted with, never this pass's: the run may have moved on, and a bind that stamped the
// newer render would record a stale card as current (or final). The pass then runs again at once, so
// a differing render is edited in.
func (n *Notifier) bindMemoedRoot(ctx context.Context, rc store.GetSlackRunContextRow, memo rootMemo) cardResult {
	w := n.cards
	insert := store.InsertSlackRunAnchorParams{RunID: rc.ID, ChannelID: memo.channel, RootTs: memo.ts}
	insert.CardFingerprint, insert.CardSeq, insert.CardRenderedStatus, insert.CardFinalAt = memo.meta.params(w.now())
	_, err := n.store.InsertSlackRunAnchor(ctx, insert)
	switch {
	case err == nil:
		w.forgetFirstRoot(rc.ID)
		n.afterRootMoved(rc)
		return cardResult{retry: true, at: w.now()}
	case errors.Is(err, pgx.ErrNoRows):
		return cardFail()
	}
	n.logf("record anchor (card, retry)", err)
	return cardFail()
}

// cardRecordFailed ends a pass whose bookkeeping write failed. No row means the anchor moved
// under the write, so the run is looked at again soon; anything else is logged and retried.
func (n *Notifier) cardRecordFailed(what string, err error) cardResult {
	if !errors.Is(err, pgx.ErrNoRows) {
		n.logf(what, err)
	}
	return cardFail()
}

// cardEditFailed classifies a failed card edit: a 429 defers every edit until its Retry-After, a
// budget denial waits for the budget's next token, anything else backs off.
func (n *Notifier) cardEditFailed(err error, prio Priority) cardResult {
	w := n.cards
	now := w.now()
	var rl *slack.RateLimitedError
	switch {
	case errors.As(err, &rl):
		at := now.Add(max(rl.RetryAfter, time.Second))
		w.mu.Lock()
		if at.After(w.editNotBefore) {
			w.editNotBefore = at
		}
		w.mu.Unlock()
		return cardResult{retry: true, at: at}
	case errors.Is(err, ErrSlackBudgetDenied):
		if at := n.nextAdmission(prio); at.After(now) {
			return cardResult{retry: true, at: at}
		}
		return cardFail()
	}
	n.logf("card: edit root", err)
	return cardFail()
}

// afterRootMoved is what a root creation or replacement hands the drain: the gate and question
// bound to the old message are gone, so a threadReconcile re-posts them against the new anchor.
// A reconcile only re-posts the open gate or question and a pending close, so it never replays a
// terminal, park, milestone, resume or publication reply that the run's own state event posts (a
// reply dropped because no anchor existed yet is an accepted edge, PRD #4845 O6).
func (n *Notifier) afterRootMoved(rc store.GetSlackRunContextRow) {
	n.enqueueReconcile(rc.ID)
}

// cardThreadWork enqueues a threadReconcile event when the run's thread has work the card pass
// can see: a missing decision (the gate or question the state calls for is not the anchor's), a
// pending gate close, a gate claim older than gateClaimStaleAfter (a crashed writer's, for the
// reconciler; only with a claimer wired), or a gate card left open after the run left
// awaiting_approval. It is the Go twin of the needs_thread arm of ClaimSlackCardSweep, which it
// mirrors: a NULL stored revision reads as 0, and a revision already decided is not asked for again.
func (n *Notifier) cardThreadWork(ctx context.Context, rc store.GetSlackRunContextRow, anchor store.SlackRunMessage) {
	gateOpen := anchor.GateTs.Valid && anchor.GateTs.String != ""
	need := false
	switch {
	case n.holdsNudge(rc.ID):
		// A health nudge a relink held back is replayed by the reconcile, which a full queue may
		// have refused: this pass runs again after that refusal and asks once more.
		need = true
	case anchor.GateClosePending:
		need = true
	case n.claimer != nil && anchor.GateState.String == gateStateSubmitting && anchor.GateClaimedAt.Valid &&
		n.cards.now().Sub(anchor.GateClaimedAt.Time) >= gateClaimStaleAfter:
		need = true
	case gateOpen && rc.Status != "awaiting_approval":
		need = true
	case rc.Status == "awaiting_approval":
		// handleGate's own condition: a plan newer than the card's generation, or a higher revision.
		count, err := n.store.CountRunPlanMessages(ctx, rc.ID)
		if err != nil || count < 1 {
			break
		}
		stored := int64(0)
		if anchor.GateGeneration.Valid {
			stored = int64(anchor.GateGeneration.Int32)
		}
		need = (count > stored || gateRevisionAdvanced(rc, anchor)) && !gateDecidedFor(anchor, rc.GateRevision)
	case rc.Status == "awaiting_input":
		need = rc.LatestQuestionID != "" && (!anchor.QuestionID.Valid || anchor.QuestionID.String != rc.LatestQuestionID)
	}
	if need {
		n.enqueueReconcile(rc.ID)
	}
}

// enqueueReconcile queues a threadReconcile event for the drain without blocking, one per run
// until the drain takes it.
func (n *Notifier) enqueueReconcile(runID uuid.UUID) {
	if _, queued := n.reconcileQueued.LoadOrStore(runID, struct{}{}); queued {
		return
	}
	select {
	case n.ch <- stateEvent{runID: runID, reconcile: true}:
	default:
		n.reconcileQueued.Delete(runID)
		n.logger.Warn("slack notifier: queue full, dropping a thread reconcile; the run is re-marked", "run", runID.String())
		n.markCardAfter(runID, PriorityStatus, n.cards.now().Add(cardQueueRetry))
	}
}

// handleReconcile is the drain's threadReconcile event: only the run's gate, question and pending
// gate close, never a root edit. A never-carded terminal anchor (no card fingerprint, not
// invalidated: a legacy anchor of a run that finished before the card existed) is left untouched:
// closing its gate would mark the card writer into editing or replacing that root. Only an
// immediate terminal state event renders such an anchor.
func (n *Notifier) handleReconcile(ctx context.Context, runID uuid.UUID) {
	n.reconcileThread(ctx, runID)
	// A health nudge a relink held back goes last, so an approval_idle nudge threads under the gate
	// the reconcile just re-posted.
	n.replayHeldNudge(ctx, runID)
}

func (n *Notifier) reconcileThread(ctx context.Context, runID uuid.UUID) {
	n.reconcileQueued.Delete(runID)
	if !n.cardActive() {
		return
	}
	rc, err := n.store.GetSlackRunContext(ctx, runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("load run context (reconcile)", err)
		}
		return
	}
	if cardExcludedKind(rc.Kind) || !n.deliverable(ctx, rc.UserID) {
		return
	}
	anchor, err := n.store.GetSlackRunMessage(ctx, runID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			n.markCard(runID, cardEventPrio(rc.Status)) // no root yet: the writer creates it
		} else {
			n.logf("load anchor (reconcile)", err)
		}
		return
	}
	if isTerminalStatus(rc.Status) && !anchor.CardFingerprint.Valid && !anchor.DeliveryInvalidatedAt.Valid {
		return
	}
	base, _ := n.baseURL(ctx)
	render := func() (string, []slack.Block) {
		blocks, fallback := rootBlocks(rc, base)
		return fallback, blocks
	}
	if n.handleGate(ctx, rc, &anchor, render, base) != stepOK {
		return
	}
	n.handleQuestion(ctx, rc, &anchor, render, base)
}
