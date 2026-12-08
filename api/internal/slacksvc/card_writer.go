package slacksvc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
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
//   - Hand-off: after a root is created or replaced the writer enqueues a reconcile (PRD
//     D32), so the drain re-posts only the open gate, question or pending close into the new
//     thread (park, publication and terminal replies dropped before the root exists are the
//     accepted O6 edge); after any write or skip it
//     checks the thread work (a missing decision, a pending gate close) and enqueues a
//     threadReconcile event for the drain when there is some.
//   - Refusal refresh (PRD #4846): an owner whose button press was refused may be looking at a card
//     that differs from the run. RequestRefusalRefresh asks for one forced redraw of that run's card,
//     paced (a request is due no earlier than the telemetry floor after the run's last write as of the
//     request, and a write made after it does not move that time; at most one request per owner is
//     promoted per floor), and a forced pass ignores the stored fingerprint: it edits the root again
//     unless the in-memory sync record proves Slack already shows this render (cardMark.force,
//     rootRecord). Every state the mechanism keeps is in memory, so a restart forgets it: the forced
//     pass then edits (the safe direction) and a request pending at the restart is lost.
//   - Controls and the Extend wake (PRD #4846): the card's action row is drawn from the run row the
//     pass's own read came from (RunCardRowSource), only while that row agrees with the run context
//     row; otherwise the card has no action row and one wake re-marks the run after the telemetry
//     floor (cardControlsOf), at status priority, which decision and terminal marks outrank (like
//     any pass, its read restarts the telemetry floor and a failed re-read backs off). A running
//     card whose Extend window has not opened yet arms one wake for the instant it opens
//     (setExtendWake), on every pass, edit or not. A wake is lost with a restart. Any later mark of
//     a running run renders it again and re-arms its Extend wake; only a quiet run, one nothing
//     marks, depends on the reconcile sweep to find its card again.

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
	// tzLinkRefreshTimeout bounds the time zone fetch OnLinkConfirmed starts (one users.info call
	// and the write of its outcome).
	tzLinkRefreshTimeout = 15 * time.Second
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
	// cardDetailsReadTimeout bounds the show_run_details lookup of one card write (issue #4952).
	cardDetailsReadTimeout = 2 * time.Second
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
// is off, and for a run the writer has already excluded (a run of an excluded kind it has not
// seen yet is marked, and its pass excludes it).
//
// A mark above telemetry is also the App Home's change signal (PRD #4848): the state, health and
// gate/question transitions that mark a card immediately are the changes a Home row shows. It is made
// before the card-active guard, because the Home does not depend on the card, and a telemetry mark
// (activity, note, usage, elapsed) never reaches it.
func (n *Notifier) markCard(runID uuid.UUID, prio Priority) {
	if prio > PriorityTelemetry {
		n.markHome(runID)
	}
	if !n.cardActive() {
		return
	}
	n.cards.mark(runID, prio)
}

// markHome tells the App Home publisher that something about the run changed (SetHomeMarker). It
// does nothing without a marker, and the marker only enqueues.
func (n *Notifier) markHome(runID uuid.UUID) {
	if fn := n.homeMarker.Load(); fn != nil {
		(*fn)(runID)
	}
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

// RequestRefusalRefresh asks for one forced redraw of a run's card after the owner's press was
// refused: the card they pressed may not show the run as it is. The redraw is paced, not
// immediate: the due time is fixed when the request is made, no earlier than the telemetry floor
// after the run's last card write as of that moment (a write made after the request does not move
// it), and the owner gets at most one promoted request per floor (see promoteRefusals). A request
// for a run that already has one pending is kept as it is, so repeated refusals cost one redraw. It
// takes one short lock and never blocks; a no-op while the card is off and for a run the writer
// has already excluded. A run of an excluded kind that the writer has not seen yet is stored and
// promoted like any other, and its pass then excludes it. ownerID is the run's owner: the pacing is
// per owner.
func (n *Notifier) RequestRefusalRefresh(runID, ownerID uuid.UUID) {
	if !n.cardActive() {
		return
	}
	n.cards.requestRefusal(runID, ownerID)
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
	if slackID == "" {
		return
	}
	lookup := n.confirmedUserLookup()
	if lookup == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cardLinkRunsTimeout)
	defer cancel()
	user, err := lookup.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("resolve linked user", err)
		}
		return
	}
	// The member's time zone is fetched for the new link whether or not the live card is on (PRD
	// #4850 module 1): quiet hours are read in it. The link writers already cleared the cached zone,
	// so the daily cadence sees a new id and fetches. The fetch has its own bound and runs when this
	// returns, after the card marks, which are the time-sensitive part.
	defer n.refreshTZAfterLink(user.ID)
	if !n.cardActive() {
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

// confirmedUserLookup is the store read that resolves a confirmed Slack id to its user: the card
// bookkeeping slice when the live card is wired, else the notifier's store when it has the read. Nil
// when neither does, which leaves OnLinkConfirmed with nothing to do.
func (n *Notifier) confirmedUserLookup() interface {
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
} {
	if n.cardStore != nil {
		return n.cardStore
	}
	if l, ok := n.store.(interface {
		GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
	}); ok {
		return l
	}
	return nil
}

// refreshTZAfterLink fetches the freshly linked member's Slack time zone under its own bound. Not
// forced: the link writers cleared the cached zone, so the cadence sees a new id. A failure is
// logged; the zone falls back to UTC until the next attempt.
func (n *Notifier) refreshTZAfterLink(userID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), tzLinkRefreshTimeout)
	defer cancel()
	if err := n.RefreshUserTZ(ctx, userID, false); err != nil {
		n.logf("fetch slack time zone after link", err)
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
	// force asks for a forced redraw (see writeCard's force): the stored fingerprint is ignored. It is
	// set only by markForced and cleared by every non-retry exit of a pass picked at or after
	// forceGen, whether or not the pass recorded (finish); it is also gone when the entry itself is
	// dropped. Only a retry exit keeps it. forceGen is gen at the moment of the latest forced mark,
	// so a forced mark landing mid-write (forceGen above the picked gen) survives that pass.
	force    bool
	forceGen uint64
}

// refusalReq is a pending request for a forced redraw after a refused press (RequestRefusalRefresh).
// at is the earliest time it may be promoted; seq is the writer's pickSeq when it was made, so a
// pass picked at or before that point (seq not above it) never satisfies it; owner paces
// promotion (one request per owner per cardTelemetryFloor).
type refusalReq struct {
	at    time.Time
	seq   uint64
	owner uuid.UUID
}

// rootRecord is the writer's in-memory knowledge of what Slack shows on one run's root message,
// built from the outcome of every chat.update attempt the edit loop makes. It is keyed by the run
// and names the root it describes: a record whose (channel, root) differs from the live anchor
// belongs to a replaced root and reads as no record. syncedFP is the fingerprint of the last edit
// Slack acknowledged, and ambiguous means some edit's outcome on this root is unknown (it may have
// been applied late, after a later one), which no later success can undo: the root keeps its taint.
type rootRecord struct {
	channel, root string
	syncedFP      string
	ambiguous     bool
}

// gateCloseWakePrefix keys the WakeAt that retries a gate close; its wake marks at decision priority
// and also offers the run's reconcile directly (promoteWakes), so the close does not wait on a card
// pass whose root edit fails.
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
	// refusals is, per run, the pending request for a forced redraw (one per run, no size bound of its
	// own, like the dirty set). ownerForcedAt is, per owner, when their next request may be promoted
	// (expired entries are pruned when one is inserted). pickSeq counts the passes pick started.
	refusals      map[uuid.UUID]refusalReq
	ownerForcedAt map[uuid.UUID]time.Time
	pickSeq       uint64
	// roots is, per run, what the edit loop knows Slack shows on the root (see rootRecord), bounded by
	// cardMemoMax: an untainted record is evicted to make room, a tainted one never is, and a run's
	// record is not removed when the run ends, so a tainted one stays until that run's root is
	// replaced: a record for another root already reads as none, and it keeps its slot until the
	// first acknowledged or unknown edit on the new root overwrites it. When an ambiguity must be
	// recorded and every slot is tainted, ambiguousOverflow is set: sticky, it turns the no-edit
	// shortcut off for every run (a forced pass always edits), because a taint that cannot be
	// remembered can no longer be ruled out.
	roots             map[uuid.UUID]rootRecord
	ambiguousOverflow bool
	// fingerprint is cardFingerprint; a test replaces it.
	fingerprint func(string, []slack.Block) string
	// detailsReadTimeout is the child deadline of the show_run_details lookup (default
	// cardDetailsReadTimeout); a test shortens it.
	detailsReadTimeout time.Duration

	// sweepAt is when the next reconcile sweep is due (zero: at once). Touched only by run.
	sweepAt time.Time

	// signalHook, when non-nil, is called at the start of signal. Test-only (nil in production); a
	// test sets it only while no other goroutine calls signal.
	signalHook func()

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
		refusals:      make(map[uuid.UUID]refusalReq),
		ownerForcedAt: make(map[uuid.UUID]time.Time),
		roots:         make(map[uuid.UUID]rootRecord),
		fingerprint:   cardFingerprint,

		detailsReadTimeout: cardDetailsReadTimeout,
	}
}

func (w *cardWriter) signal() {
	if w.signalHook != nil {
		w.signalHook()
	}
	select {
	case w.wake <- struct{}{}:
	default: // a full channel is fine: the dirty set holds the mark
	}
}

// mark records a mark; a mark of a higher priority than the entry's makes it due at once.
func (w *cardWriter) mark(runID uuid.UUID, prio Priority) {
	w.mu.Lock()
	e := w.markLocked(runID, prio)
	w.mu.Unlock()
	if e == nil {
		return // excluded: nothing was marked, nothing to wake
	}
	w.signal()
}

// markLocked is mark's critical section; the caller holds w.mu. It returns the run's entry, or nil
// (marking nothing) for an excluded run.
func (w *cardWriter) markLocked(runID uuid.UUID, prio Priority) *cardMark {
	if _, ex := w.excluded[runID]; ex {
		return nil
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
	return e
}

// markForced is mark that also asks for a forced redraw (cardMark.force) in the same critical
// section: forceGen is the entry's gen after this mark's increment, so a pass already picked (at an
// older gen) can never clear it. It reports false, and does nothing, for an excluded run. Only the
// refusal promotion makes forced marks, at PriorityDecision (promoteRefusals, which holds w.mu and so
// uses markForcedLocked).
func (w *cardWriter) markForced(runID uuid.UUID, prio Priority) bool {
	w.mu.Lock()
	ok := w.markForcedLocked(runID, prio)
	w.mu.Unlock()
	if ok {
		w.signal()
	}
	return ok
}

func (w *cardWriter) markForcedLocked(runID uuid.UUID, prio Priority) bool {
	e := w.markLocked(runID, prio)
	if e == nil {
		return false
	}
	e.force, e.forceGen = true, e.gen
	return true
}

// markNow is mark that also makes an existing entry due at once: a retry waiting out the
// undeliverable memo must not outlast the link confirmation that lifted it.
//
// The mark and the clearing of the backoff share one critical section, so the writer the signal
// wakes never sees the entry still backed off.
func (w *cardWriter) markNow(runID uuid.UUID, prio Priority) {
	w.mu.Lock()
	e := w.markLocked(runID, prio)
	if e != nil {
		e.notBefore, e.fails = time.Time{}, 0
	}
	w.mu.Unlock()
	if e != nil {
		w.signal()
	}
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
	w.mu.Lock()
	armed := w.wakeAtLocked(runID, t, key)
	w.mu.Unlock()
	if armed {
		w.signal()
	}
}

// wakeAtLocked arms the wake unless its key is armed or consumed; the caller holds w.mu and signals
// the writer when it reports true.
func (w *cardWriter) wakeAtLocked(runID uuid.UUID, t time.Time, key string) bool {
	k := wakeKey{runID, key}
	if _, seen := w.wakeKeys[k]; seen {
		return false
	}
	if len(w.wakeKeys) >= cardMemoMax {
		clear(w.wakeKeys) // loses only the not-re-armed guarantee of old keys
	}
	w.wakeKeys[k] = struct{}{}
	w.wakes = append(w.wakes, wakeEntry{k, t})
	return true
}

// setExtendWake arms a running card's quiet-run wake (extendWakePrefix): the run has one pending
// extend wake at most. Arming a new identity removes the pending unfired wake and forgets its key,
// so an identity that comes back later arms again; an identity already armed or already fired is
// left as it is and removes nothing (a fired key stays consumed and is never armed again).
func (w *cardWriter) setExtendWake(runID uuid.UUID, t time.Time, key string) {
	w.mu.Lock()
	if _, seen := w.wakeKeys[wakeKey{runID, key}]; seen {
		w.mu.Unlock()
		return
	}
	w.dropExtendWakesLocked(runID)
	w.wakeAtLocked(runID, t, key)
	w.mu.Unlock()
	w.signal()
}

// clearExtendWake removes the run's pending unfired extend wake and forgets its key: a render of a
// run that is no longer running has nothing to wake for.
func (w *cardWriter) clearExtendWake(runID uuid.UUID) {
	w.mu.Lock()
	w.dropExtendWakesLocked(runID)
	w.mu.Unlock()
}

// armAgreeRetry arms the one re-read a pass whose run row disagreed with its run context asks for
// (cardControlsOf), unless the run already has such a re-read pending: a disagreement that lasts
// across passes keeps a single retry chain per run instead of one per pass that disagreed, so other
// marks landing meanwhile cannot multiply the run's reads.
func (w *cardWriter) armAgreeRetry(runID uuid.UUID, t time.Time, key string) {
	w.mu.Lock()
	for _, e := range w.wakes {
		if e.run == runID && strings.HasPrefix(e.key, cardAgreeWakePrefix) {
			w.mu.Unlock()
			return
		}
	}
	armed := w.wakeAtLocked(runID, t, key)
	w.mu.Unlock()
	if armed {
		w.signal()
	}
}

// dropExtendWakesLocked removes every pending extend wake of the run, together with its memo key.
// Fired wakes are no longer pending, so their consumed keys stay.
func (w *cardWriter) dropExtendWakesLocked(runID uuid.UUID) {
	kept := w.wakes[:0]
	for _, e := range w.wakes {
		if e.run == runID && strings.HasPrefix(e.key, extendWakePrefix) {
			delete(w.wakeKeys, e.wakeKey)
			continue
		}
		kept = append(kept, e)
	}
	w.wakes = kept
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
		if strings.HasPrefix(k.key, gateCloseWakePrefix) {
			// The close is a decision-priority edit: a status-starved budget must not strand it.
			w.mark(k.run, PriorityDecision)
			// A card pass whose root edit fails returns before the thread work that closes the gate,
			// so the due wake also offers the reconcile directly. offerReconcile, not
			// enqueueReconcile: a full queue must not fall back to a held mark, which would delay
			// the Decision pass just marked.
			if w.n != nil {
				w.n.offerReconcile(k.run)
			}
			continue
		}
		w.mark(k.run, PriorityStatus)
	}
	return next
}

// requestRefusal records a pending refusal refresh for the run unless it has one (an existing request
// is kept: repeated refusals collapse into one redraw). The request is due at the later of now and
// the telemetry floor after the run's last write. It never touches the run's dirty entry: promotion
// does, when the request is due. It wakes the writer so a sleeping loop learns when to wake next.
func (w *cardWriter) requestRefusal(runID, ownerID uuid.UUID) {
	w.mu.Lock()
	if _, ex := w.excluded[runID]; ex {
		w.mu.Unlock()
		return
	}
	if _, pending := w.refusals[runID]; !pending {
		at := w.now()
		if lw, ok := w.lastWrite[runID]; ok {
			if f := lw.Add(cardTelemetryFloor); f.After(at) {
				at = f
			}
		}
		w.refusals[runID] = refusalReq{at: at, seq: w.pickSeq, owner: ownerID}
	}
	w.mu.Unlock()
	w.signal()
}

// promoteRefusals turns the refusal requests due at now into forced marks at decision priority and
// returns the earliest time one still pending becomes promotable. A request is due when its own
// time and its owner's floor have both passed. Per owner only the due request with the earliest
// (at, seq) is promoted (the run id breaks an exact tie, so the order is deterministic), and doing
// so holds that owner's other requests back for another cardTelemetryFloor: a flood from one owner
// costs at most one forced pass (one read permit, one chat.update) per floor and cannot spend the
// read window or the edit budget other runs need. A held request stays pending, never dropped, so
// each is served in turn; a request whose run was excluded is deleted without a mark. The owner's
// floor starts only when an entry was actually marked. The whole step runs under w.mu, so no
// concurrent exclusion can slip between the deletion of a request and its mark.
func (w *cardWriter) promoteRefusals(now time.Time) (next time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.refusals) == 0 {
		return time.Time{}
	}
	chosen := make(map[uuid.UUID]uuid.UUID) // owner -> the run to promote
	for run, req := range w.refusals {
		if _, ex := w.excluded[run]; ex {
			delete(w.refusals, run)
			continue
		}
		if now.Before(req.at) || now.Before(w.ownerForcedAt[req.owner]) {
			continue
		}
		if cur, ok := chosen[req.owner]; !ok || refusalBefore(run, req, cur, w.refusals[cur]) {
			chosen[req.owner] = run
		}
	}
	for owner, run := range chosen {
		delete(w.refusals, run)
		if !w.markForcedLocked(run, PriorityDecision) {
			continue
		}
		for o, at := range w.ownerForcedAt { // prune the floors that have lapsed
			if !at.After(now) {
				delete(w.ownerForcedAt, o)
			}
		}
		w.ownerForcedAt[owner] = now.Add(cardTelemetryFloor)
	}
	for _, req := range w.refusals {
		due := req.at
		if f := w.ownerForcedAt[req.owner]; f.After(due) {
			due = f
		}
		if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return next
}

// refusalBefore orders two pending requests: earlier at, then earlier seq, then the lower run id.
func refusalBefore(aRun uuid.UUID, a refusalReq, bRun uuid.UUID, b refusalReq) bool {
	switch {
	case !a.at.Equal(b.at):
		return a.at.Before(b.at)
	case a.seq != b.seq:
		return a.seq < b.seq
	}
	return bytes.Compare(aRun[:], bRun[:]) < 0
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
// failure backoff). admission is set only when the retry time is the budget's next admission for
// admitPrio, the priority the denied write was made at: finish drops that time when a stronger mark
// landed mid-write. recorded is true only when the pass left the store's render record equal to
// what Slack was just told or provably already shows: a successful RecordSlackCardRender (after an
// edit, or after a proven skip of it) or a first root or replacement root recorded with its anchor.
// A pass that only checked an unchanged fingerprint (RecordSlackCardCheck) records nothing, because
// the stored fingerprint it matched may differ from what Slack shows.
type cardResult struct {
	retry     bool
	at        time.Time
	backoff   bool
	recorded  bool
	admission bool
	admitPrio Priority
}

func cardFail() cardResult { return cardResult{retry: true, backoff: true} }

func backoffFor(fails int) time.Duration {
	d := cardBackoffMin
	for i := 1; i < fails && d < cardBackoffMax; i++ {
		d *= 2
	}
	return min(d, cardBackoffMax)
}

// cardPick is the entry pick selected: the run, the strongest priority of the marks it serves, the
// entry's gen and force at that moment, and the pass's sequence number (pickSeq after the pick).
type cardPick struct {
	run   uuid.UUID
	prio  Priority
	gen   uint64
	force bool
	seq   uint64
}

// pick selects the next due entry: highest priority, then the oldest last write. next is the
// earliest time an entry not yet due becomes due. A pick advances pickSeq, so a refusal request made
// while the pass runs carries a seq the pass's own seq does not exceed. The scan covers the whole
// dirty set; BenchmarkCardWriterPick measures its cost at live-run scales.
func (w *cardWriter) pick(now time.Time) (p cardPick, found bool, next time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var bestLast time.Time
	var runID uuid.UUID
	var prio Priority
	var gen uint64
	var force bool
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
	if !found {
		return cardPick{}, false, next
	}
	w.dirty[runID].pend = 0 // from here on, pend holds only the marks this serve did not see
	w.pickSeq++
	return cardPick{run: runID, prio: prio, gen: gen, force: force, seq: w.pickSeq}, true, next
}

// finish settles the entry a pass served. A pass that recorded satisfies the run's pending refusal
// request when it was picked after the request was made (its seq is above the request's): that pass
// read the run after the refusal, so its render is at least as fresh as the redraw the request asked
// for. A pass picked before the request (it may finish after) and a pass that only checked an
// unchanged fingerprint never do. Every non-retry exit ends the forced redraw it served, recorded or
// not (a card that is off, a run that is gone or excluded, a finished run whose owner cannot be
// delivered to), unless a forced mark landed meanwhile (forceGen above the picked gen): a plain mark
// that landed mid-write keeps the entry at its own strength, never at the served force's. Only a
// retry exit keeps force as it was, so a permanently rejected edit keeps its force and retries at
// the failure backoff, like any edit error. A non-retry exit drops the entry unless a mark landed
// mid-write. A retry exit applies the result's time, except that an admission time (the budget
// denied the pass at admitPrio) is dropped when a mark above admitPrio landed mid-write: the entry
// then keeps the not-before markLocked left, which that priority raise cleared.
func (w *cardWriter) finish(p cardPick, res cardResult, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	runID, gen := p.run, p.gen
	if res.recorded {
		if req, ok := w.refusals[runID]; ok && req.seq < p.seq {
			delete(w.refusals, runID)
		}
	}
	e := w.dirty[runID]
	if e == nil {
		return
	}
	if !res.retry {
		if e.force && e.forceGen <= gen {
			e.force = false
		}
		if e.gen == gen {
			delete(w.dirty, runID)
		} else { // a mark landed mid-write: the entry stays, ready now, at the strength of those marks only
			e.notBefore, e.fails = time.Time{}, 0
			e.prio, e.pend = e.pend, 0
		}
		return
	}
	// An admission time computed for the priority the pass served is stale once a stronger mark landed
	// mid-write (pend above admitPrio): that mark cleared notBefore in markLocked, and re-applying the
	// old time would push a pass the stronger priority may be admitted for out to it.
	promoted := res.admission && e.pend > res.admitPrio
	e.prio = max(e.prio, e.pend)
	e.pend = 0
	at := res.at
	if promoted {
		return
	}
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
	refusalNext := w.promoteRefusals(now)
	p, found, next := w.pick(now)
	for _, t := range []time.Time{wakeNext, refusalNext} {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	if !found {
		return false, next
	}
	res := w.n.writeCard(ctx, p.run, p.prio, p.force)
	w.finish(p, res, w.now())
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
			if prio > PriorityTelemetry {
				n.markHome(r.RunID) // a state the Home may have missed; telemetry-only drift is no Home change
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

// renderCard builds the card for a view: its blocks, the fallback text and the fingerprint. A
// compact live card's fingerprint carries the mode (compactFingerprint): block ids are stripped
// before hashing, so a card whose only details content is the PR link or the health flag would
// otherwise hash the same in both modes and a preference flip would be skipped.
func (w *cardWriter) renderCard(v cardView, base string) (blocks []slack.Block, fallback, fp string) {
	v.planFallback = v.planFallback || w.noPlan.Load()
	blocks, fallback = cardBlocks(v, base, cardNonce)
	fp = w.fingerprint(fallback, blocks)
	if v.Compact && !v.Terminal && fp != "" {
		fp = compactFingerprint(fp)
	}
	return blocks, fallback, fp
}

// compactFingerprint marks a compact card's fingerprint as its own. cardFingerprint strips block
// ids, so a card whose only difference between the two modes is a card_pr or card_health block
// instead of card_details (a PR-only or health-only card) would hash the same in both modes, and a
// preference flip would be skipped as an unchanged render. Hashing the mode in keeps the two
// fingerprints apart, so the flip edits the card.
func compactFingerprint(fp string) string {
	sum := sha256.Sum256([]byte(fp + "\x00compact"))
	return hex.EncodeToString(sum[:])
}

// writeCard serves one run's mark: it reads the run, renders its card and makes the one write the
// anchor needs (see the file comment). prio is the strongest priority of the marks it serves.
//
// force is a forced redraw (a refusal refresh): the stored fingerprint is not trusted, because it
// records what the store was told and Slack may show something else (an edit whose reply was lost
// and that landed late, an edit made before a restart). A forced pass therefore edits the root
// even when the stored fingerprint equals the render, and skips the chat.update only on proof
// from the in-memory sync record (rootSynced); it then records the render, which is what ends the
// force. An unforced pass behaves exactly as it did before the forced redraw existed.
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
	// One read gives the DTO and, from a source that has it, the run row the DTO was built from.
	var (
		dto     apitypes.RunDTO
		readAt  time.Time
		row     store.Run
		haveRow bool
	)
	if rs, ok := src.(RunCardRowSource); ok {
		dto, readAt, row, err = rs.RunCardRow(ctx, rc.UserID, runID)
		haveRow = err == nil
	} else {
		dto, readAt, err = src.RunCard(ctx, rc.UserID, runID)
	}
	if err != nil {
		n.logf("card: read run", err)
		return cardFail()
	}
	pp := n.publicationParkOf(ctx, rc)
	base, _ := n.baseURL(ctx)
	view := projectCard(dto, rc, pp, readAt)
	// The action row, drawn only while the row the read came from agrees with rc, and the quiet-run
	// wake; both are decided before any write, so a skipped edit still arms the wake.
	n.cardControlsOf(ctx, rc, row, haveRow, readAt).applyTo(&view)
	if !view.Terminal {
		view.Compact = !n.cardShowsDetails(ctx, rc.UserID)
	}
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
		return cardResult{recorded: true} // the new root is recorded with its anchor

	case n.verifier.Check(channel, anchor) == VerdictMismatch:
		_, ok := n.replaceAnchorCard(ctx, rc, anchor, render, meta, dmRef{channel, slackID})
		if !ok {
			return cardFail()
		}
		n.afterRootMoved(rc)
		return cardResult{recorded: true}
	}

	// A live anchor on the verified DM: an equal fingerprint makes no call, unless the pass is forced.
	var current store.SlackRunMessage
	recorded := false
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
		if !force || !w.rootSynced(runID, anchor, fp) {
			editPrio := prio
			switch {
			case view.Terminal && editPrio < PriorityTerminal:
				editPrio = PriorityTerminal
			case editPrio == 0:
				editPrio = PriorityStatus
			}
			if force {
				editPrio = max(editPrio, PriorityDecision)
			}
			for attempt := 0; ; attempt++ {
				st, err := n.sendAnchoredCard(ctx, rc, &anchor, render, meta, func(ch string) error {
					return n.poster.UpdateBlocks(WithSlackPriority(ctx, editPrio), ch, anchor.RootTs, fallback, blocks)
				})
				if st == stepMoved {
					n.afterRootMoved(rc)
					return cardResult{recorded: true} // the replacement root carries this render
				}
				if st == stepStop {
					return cardFail()
				}
				// stepOK: the edit really ran, so its outcome says what Slack may show now. The
				// fingerprint is the one just sent (after a replan, the replanned one).
				w.noteEdit(runID, anchor.ChannelID, anchor.RootTs, meta.fingerprint, err)
				if err == nil {
					break
				}
				if attempt == 0 && isInvalidBlocks(err) && hasPlanBlock(blocks) {
					meta.replan() // retried once, through the same admission
					continue
				}
				return n.cardEditFailed(err, editPrio)
			}
		}
		row, err := n.cardStore.RecordSlackCardRender(ctx, store.RecordSlackCardRenderParams{
			CardFingerprint: pgconv.TextOrNull(meta.fingerprint), CardSeq: pgtype.Int8{Int64: meta.seq, Valid: true},
			CardRenderedStatus: pgconv.Text(meta.status), Final: meta.final,
			RunID: runID, ChannelID: anchor.ChannelID, RootTs: anchor.RootTs,
		})
		if err != nil {
			return n.cardRecordFailed("record card render", err)
		}
		current, recorded = row, true
	}
	w.setLastWrite(runID, w.now())
	if meta.final {
		w.forgetLastWrite(runID)
	}
	n.cardThreadWork(ctx, rc, current)
	return cardResult{recorded: recorded}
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
			return cardResult{retry: true, at: at, admission: true, admitPrio: prio}
		}
		return cardFail()
	}
	n.logf("card: edit root", err)
	return cardFail()
}

// cardEditFate is what an UpdateBlocks attempt tells the writer about what Slack shows afterwards.
type cardEditFate int

const (
	// fateApplied: Slack acknowledged the edit, the message shows what was sent.
	fateApplied cardEditFate = iota
	// fateRefused: Slack did not apply the edit and never will (the call was not sent, was denied by
	// the budget, or Slack answered with a rejection), so the message shows what it showed before.
	fateRefused
	// fateUnknown: the edit may or may not have been applied, now or later.
	fateUnknown
)

// refusedEditCodes are the Slack error codes (as a SlackErrorResponse VALUE) that mean the edit was
// rejected and not applied: the closed list of definite refusals the card edit path knows of.
var refusedEditCodes = []string{"invalid_blocks", "message_not_found", "channel_not_found", "cant_update_message", "edit_window_closed", "is_archived"}

// classifyCardEdit reads the error of one UpdateBlocks attempt. The list of definite outcomes is
// closed: a nil error is applied; the budget's denial, ErrSlackNotSent, a 429 carrying a parseable
// Retry-After (*slack.RateLimitedError) and a SlackErrorResponse value whose code is in
// refusedEditCodes are refused; everything else is unknown, including a 429 without a usable
// Retry-After and any 5xx (slack.StatusCodeError), an unparseable Retry-After (*strconv.NumError), a
// context deadline or cancellation, a url, net or dial error, an unlisted Slack code, and any error
// not named here, because none of those proves Slack did not apply the edit. A residual: slack-go
// returns a nil error for an {"ok":false} reply with an empty error field, which reads as applied.
func classifyCardEdit(err error) cardEditFate {
	if err == nil {
		return fateApplied
	}
	var rl *slack.RateLimitedError
	var se slack.SlackErrorResponse
	switch {
	case errors.Is(err, ErrSlackBudgetDenied), errors.Is(err, ErrSlackNotSent), errors.As(err, &rl):
		return fateRefused
	case errors.As(err, &se) && slices.Contains(refusedEditCodes, se.Err):
		return fateRefused
	}
	return fateUnknown
}

// noteEdit folds one UpdateBlocks attempt on the live root (channel, root) into the run's sync
// record. An applied edit sets syncedFP to the fingerprint sent; it keeps the root's taint if the
// record already described this root, and starts an untainted record when it described another
// root (or none). A refused edit changes nothing. An unknown outcome taints the root and forgets
// syncedFP, since Slack may show the sent render, an earlier one, or the sent one later; a later
// success never clears the taint, because the unknown edit may still land after it.
//
// The table is bounded by cardMemoMax. A new run's record evicts an untainted one when full; a
// tainted one is never evicted. A success that finds every slot tainted is not stored (the run
// simply has no proof, so a forced pass edits). A taint that finds every slot tainted cannot be
// stored, so ambiguousOverflow is set instead: sticky for the life of the process and logged once,
// it disables the no-edit shortcut for every run, because some root's taint may now be lost.
func (w *cardWriter) noteEdit(runID uuid.UUID, channel, root, sentFP string, err error) {
	fate := classifyCardEdit(err)
	if fate == fateRefused {
		return
	}
	w.mu.Lock()
	rec, have := w.roots[runID]
	same := have && rec.channel == channel && rec.root == root
	if !same {
		rec = rootRecord{channel: channel, root: root}
	}
	if fate == fateApplied {
		rec.syncedFP = sentFP
	} else {
		rec.syncedFP, rec.ambiguous = "", true
	}
	newlyOverflowed := false
	if !have && len(w.roots) >= cardMemoMax && !w.evictUntaintedRootLocked() {
		if rec.ambiguous && !w.ambiguousOverflow {
			w.ambiguousOverflow, newlyOverflowed = true, true
		}
	} else {
		w.roots[runID] = rec
	}
	w.mu.Unlock()
	if newlyOverflowed {
		w.n.logger.Warn("slack card: every root sync record is tainted by an edit of unknown outcome; forced card redraws will always edit from now on")
	}
}

// evictUntaintedRootLocked drops one arbitrary untainted record, reporting whether there was one.
// The caller holds w.mu.
func (w *cardWriter) evictUntaintedRootLocked() bool {
	for id, rec := range w.roots {
		if !rec.ambiguous {
			delete(w.roots, id)
			return true
		}
	}
	return false
}

// rootSynced reports whether the sync record proves Slack already shows this render on the live
// anchor, so a forced pass may skip the chat.update: a non-empty fingerprint, no overflow, a record
// for exactly this (channel, root), untainted, whose last acknowledged edit carried fp. A record of
// another root (the root was replaced) is no proof.
func (w *cardWriter) rootSynced(runID uuid.UUID, anchor store.SlackRunMessage, fp string) bool {
	if fp == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	rec, ok := w.roots[runID]
	return ok && !w.ambiguousOverflow && !rec.ambiguous &&
		rec.channel == anchor.ChannelID && rec.root == anchor.RootTs && rec.syncedFP == fp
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
		if !need && rc.LatestQuestionID != "" {
			need = n.questionDigestStale(ctx, rc.ID, anchor)
		}
	}
	if need {
		n.enqueueReconcile(rc.ID)
	}
}

// questionDigestStale is cardThreadWork's same-id arm (issue #4869), for an anchor that already
// names the latest question id: true when it has a card ts and its recorded digest is NULL or empty
// (the Go twin of the needs_thread SQL arm: a legacy row), or a hex digest that differs from the latest payload's. The
// hex-mismatch arm is Go-only because SQL cannot compute the digest. The no-payload sentinel sets
// neither: a payload-less card has no payload to be stale against. A failed read or parse is not
// work.
func (n *Notifier) questionDigestStale(ctx context.Context, runID uuid.UUID, anchor store.SlackRunMessage) bool {
	if !anchor.QuestionID.Valid || anchor.QuestionID.String == "" {
		return false
	}
	if !anchor.QuestionDigest.Valid || anchor.QuestionDigest.String == "" {
		// The SQL arm: a posted card (question_ts set) with no recorded digest.
		return anchor.QuestionTs.Valid && anchor.QuestionTs.String != ""
	}
	if anchor.QuestionDigest.String == runquestion.NoPayloadDigest {
		return false
	}
	raw, err := n.store.GetLatestRunQuestion(ctx, runID)
	if err != nil {
		return false
	}
	q, ok := runquestion.Parse(raw)
	if !ok || q.QuestionID != anchor.QuestionID.String {
		return false
	}
	return runquestion.Digest(q) != anchor.QuestionDigest.String
}

// enqueueReconcile queues a threadReconcile event for the drain without blocking, one per run
// until the drain takes it.
func (n *Notifier) enqueueReconcile(runID uuid.UUID) {
	if n.offerReconcile(runID) {
		return
	}
	n.logger.Warn("slack notifier: queue full, dropping a thread reconcile; the run is re-marked", "run", runID.String())
	n.markCardAfter(runID, PriorityStatus, n.cards.now().Add(cardQueueRetry))
}

// offerReconcile queues a threadReconcile event for the drain without blocking, one per run until
// the drain takes it. It reports whether the run's reconcile is queued: true when this call queued
// it or one was already queued, false when the queue was full (the marker is then removed and
// nothing else is done; enqueueReconcile adds a held re-mark).
func (n *Notifier) offerReconcile(runID uuid.UUID) bool {
	if _, queued := n.reconcileQueued.LoadOrStore(runID, struct{}{}); queued {
		return true
	}
	select {
	case n.ch <- stateEvent{runID: runID, reconcile: true}:
		return true
	default:
		n.reconcileQueued.Delete(runID)
		return false
	}
}

// handleReconcile is the drain's threadReconcile event: only the run's gate, question and pending
// gate close, never a root edit. A never-carded terminal anchor (no card fingerprint, not
// invalidated: a legacy anchor of a run that finished before the card existed) is left untouched:
// closing its gate would mark the card writer into editing or replacing that root. Only an
// immediate terminal state event renders such an anchor.
func (n *Notifier) handleReconcile(ctx context.Context, runID uuid.UUID) {
	view := n.reconcileThread(ctx, runID)
	// A health nudge a relink held back goes last, so an approval_idle nudge threads under the gate
	// the reconcile just re-posted. It shares the owner's view the reconcile read.
	n.replayHeldNudge(ctx, runID, view)
}

// reconcileThread re-posts the run's open gate or question and returns the owner's view it read for
// that (nil when it returned before the run's owner was known).
func (n *Notifier) reconcileThread(ctx context.Context, runID uuid.UUID) viewFn {
	n.reconcileQueued.Delete(runID)
	if !n.cardActive() {
		return nil
	}
	rc, err := n.store.GetSlackRunContext(ctx, runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("load run context (reconcile)", err)
		}
		return nil
	}
	if cardExcludedKind(rc.Kind) || !n.deliverable(ctx, rc.UserID) {
		return nil
	}
	anchor, err := n.store.GetSlackRunMessage(ctx, runID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			n.markCard(runID, cardEventPrio(rc.Status)) // no root yet: the writer creates it
		} else {
			n.logf("load anchor (reconcile)", err)
		}
		return nil
	}
	if isTerminalStatus(rc.Status) && !anchor.CardFingerprint.Valid && !anchor.DeliveryInvalidatedAt.Valid {
		return nil
	}
	base, _ := n.baseURL(ctx)
	render := func() (string, []slack.Block) {
		blocks, fallback := rootBlocks(rc, base)
		return fallback, blocks
	}
	// The recovery obeys quiet hours (PRD #4850): handleGate and handleQuestion consult the owner's
	// quiet window, read lazily and at most once for this event, before they post a decision.
	view := n.viewFor(ctx, rc.UserID)
	if n.handleGate(ctx, rc, &anchor, render, base, view) != stepOK {
		return view
	}
	n.handleQuestion(ctx, rc, &anchor, render, base, view)
	return view
}
