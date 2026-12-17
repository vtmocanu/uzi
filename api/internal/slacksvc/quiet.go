package slacksvc

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Quiet hours at the notifier (PRD #4850 module 4). During the owner's window the informational
// classes (outcome, progress, health, automation, attention) are not posted: the post's own op is
// replaced by a deferral that writes one slack_deferred_items row, and everything around the op (the
// verifier, the relink handling and the markers that follow a delivered post) runs as it would after
// a delivery, so nothing replays when the window ends. A decision (plan gate or question card) waits
// only when the owner opted in. The account class never waits.
//
// This file is the policy and its one write path. The summary that surfaces the rows, the retry of a
// deferred decision and the scheduler live elsewhere.

// QuietStore is the slice of the store quiet hours need. It is discovered on the notifier's
// preferences store (the way tzStore finds SlackTZStore), not part of NotifyPrefsStore or
// NotifierStore: a notifier whose preferences store lacks it behaves as #4849 left it, with every
// owner outside any window. *store.Queries satisfies it.
type QuietStore interface {
	GetSlackNotifyContext(ctx context.Context, userID uuid.UUID) (store.GetSlackNotifyContextRow, error)
	DeferSlackItem(ctx context.Context, arg store.DeferSlackItemParams) (store.DeferSlackItemRow, error)
	DeferSlackNotificationDurable(ctx context.Context, arg store.DeferSlackNotificationDurableParams) ([]store.DeferSlackNotificationDurableRow, error)
	MarkSlackDecisionAnchored(ctx context.Context, arg store.MarkSlackDecisionAnchoredParams) (int64, error)
	// GetSlackDeferredItemByKey is the self_improve gate DM's lookup of its own deferral row
	// (selfimprove_gate.go): the live row first, else the newest consumed one; pgx.ErrNoRows = none.
	GetSlackDeferredItemByKey(ctx context.Context, arg store.GetSlackDeferredItemByKeyParams) (store.SlackDeferredItem, error)
}

var _ QuietStore = (*store.Queries)(nil)

func (n *Notifier) quietStore() (QuietStore, bool) {
	if n.prefs == nil {
		return nil, false
	}
	qs, ok := n.prefs.(QuietStore)
	return qs, ok
}

// now is the notifier's clock, the one the card writer uses; tests drive both through it.
func (n *Notifier) now() time.Time { return n.cards.now() }

// The deferred-item routes (slack_deferred_items.route). A quiet-hours row waits for the end of the
// owner's window and is surfaced by the quiet-hours summary; a digest row (Digest only, PRD #4850
// M2) has no window and is surfaced by the daily digest.
const (
	routeQuiet  = "quiet"
	routeDigest = "digest"
)

// quietHours is an owner's quiet window as read from the store: minutes of the day in the owner's
// zone. The zero value is no window.
type quietHours struct {
	on               bool
	startMin, endMin int
	loc              *time.Location
	// decisions is the opt-in that lets plan and question cards wait too.
	decisions bool
}

// inWindow reports whether now is inside the window and the instant that window ends.
func (q quietHours) inWindow(now time.Time) (bool, time.Time) {
	if !q.on {
		return false, time.Time{}
	}
	return inQuiet(now, q.startMin, q.endMin, q.loc)
}

// digestSetting is an owner's daily digest time as read from the store: minute of the day in the
// owner's zone. The zero value is no digest.
type digestSetting struct {
	on    bool
	atMin int
	loc   *time.Location
	// setAt is when the time was last changed (digest_set_at); the zero time when the store holds
	// none. A date whose due instant is not after it is never sent (the scheduler's rule).
	setAt time.Time
	// fence is the stored values this setting was read from, which the digest's transitions are
	// fenced on (MarkSlackSendStarted, FinishSlackSendSkipped): a save in between refuses them.
	fence digestFence
}

// digestFence is the stored digest settings a decision was made with: digest_at, digest_set_at and
// the fenced Slack zone ("" = none, the UTC fallback), exactly as GetSlackNotifyContext returned them.
type digestFence struct {
	at    pgtype.Time
	setAt pgtype.Timestamptz
	tz    string
}

// notifyView is everything the notifier decides a post with, read once per drained event: the
// owner's choice for each class (#4849), their quiet window and their digest time. The one deliberate
// exception is a judge review DM with a run: its reviewed-run lookup (judgeRunLabel) is a store round
// trip, so handleNotify reads a second, fresh view after it and decides the routing again.
type notifyView struct {
	prefs  notifyPrefs
	quiet  quietHours
	digest digestSetting
}

// defers reports whether an informational post of class c waits now, and until when. Decisions and
// the account class are never decided here: a decision waits only through decisionDeferred, and an
// account notice never waits.
func (v notifyView) defers(c notifyClass, now time.Time) (bool, time.Time) {
	switch c {
	case classOutcome, classProgress, classHealth, classAutomation, classAttention:
		return v.quiet.inWindow(now)
	}
	return false, time.Time{}
}

// viewFn is the lazy, memoized read of an owner's notifyView for one drained event: the first call
// reads the store, every later call returns the same view. A second viewFor of the same drained event
// is a fresh read. Each of the drain entry points handle, handleHealth, reconcileThread and handleNotify
// builds one and passes it down, so a re-driven pass, a replayed nudge or a second gate decision of
// the event never reads again. The one exception among those four is handleNotify's judge_review lookup
// path, which takes a deliberate second, fresh read after the run lookup and before the destination re-check.
// (The flush and digest paths re-read on purpose too: flushSummary and digestStillOwed.)
type viewFn func() notifyView

func (n *Notifier) viewFor(ctx context.Context, userID uuid.UUID) viewFn {
	var (
		once sync.Once
		v    notifyView
	)
	return func() notifyView {
		once.Do(func() { v = n.readView(ctx, userID) })
		return v
	}
}

// readView reads the owner's preferences and quiet window. With a QuietStore that is one
// GetSlackNotifyContext; without one it is #4849's GetSlackNotifyPrefs and no quiet window. No
// store, no saved row and a failed read all give the defaults and no window: a read that fails must
// never turn a post into a held-back or deferred one (PRD #4849 D-c), so the worst a database error
// does is let the owner be pinged as before; the defaults never say digest_only, so a failed read
// never routes a notice into the digest either. A stored automation value this version does not act
// on is neither card_only, off nor digest_only, so it posts like ping.
func (n *Notifier) readView(ctx context.Context, userID uuid.UUID) notifyView {
	def := notifyView{prefs: defaultNotifyPrefs()}
	if n.prefs == nil {
		return def
	}
	if qs, ok := n.quietStore(); ok {
		row, err := qs.GetSlackNotifyContext(ctx, userID)
		switch {
		case err == nil:
			n.lazyTZRefresh(userID, tzInputOfContext(row))
			return viewOfContext(row)
		case errors.Is(err, pgx.ErrNoRows):
			return def
		default:
			n.logf("load slack notification context", err)
			return def
		}
	}
	row, err := n.prefs.GetSlackNotifyPrefs(ctx, userID)
	switch {
	case err == nil:
		return notifyView{prefs: notifyPrefs{outcome: row.Outcome, progress: row.Progress, health: row.Health, automation: row.Automation}}
	case errors.Is(err, pgx.ErrNoRows):
		return def
	default:
		n.logf("load slack notification preferences", err)
		return def
	}
}

// viewOfContext turns the stored context into the view. A window needs both times and different
// ones (the table refuses anything else, so a row that says otherwise is read as no window); the
// zone is the fenced one, falling back to UTC (EffectiveTZ), and is only resolved when a quiet window
// or a digest time is set (it loads a time zone, which an owner with neither never needs). A digest
// is on when digest_at is set.
func viewOfContext(row store.GetSlackNotifyContextRow) notifyView {
	v := notifyView{prefs: notifyPrefs{outcome: row.Outcome, progress: row.Progress, health: row.Health, automation: row.Automation}}
	quietSet := row.QuietStart.Valid && row.QuietEnd.Valid
	if !quietSet && !row.DigestAt.Valid {
		return v
	}
	loc, _, _ := EffectiveTZ(row.FencedTz)
	if quietSet {
		start, end := minutesOf(row.QuietStart), minutesOf(row.QuietEnd)
		if start != end {
			v.quiet = quietHours{on: true, startMin: start, endMin: end, loc: loc, decisions: row.DecisionsRespectQuiet}
		}
	}
	if row.DigestAt.Valid {
		v.digest = digestSetting{on: true, atMin: minutesOf(row.DigestAt), loc: loc,
			fence: digestFence{at: row.DigestAt, setAt: row.DigestSetAt, tz: row.FencedTz}}
		if row.DigestSetAt.Valid {
			v.digest.setAt = row.DigestSetAt.Time
		}
	}
	return v
}

// minutesOf is the minute of the day of a stored time of day.
func minutesOf(t pgtype.Time) int { return int(t.Microseconds / int64(time.Minute/time.Microsecond)) }

// Deferral keys (PRD #4850 module 3). Decisions are exact, informational rows coalesce per run.
// The "gate:" and "question:" forms are a contract with MarkSlackDecisionAnchored, which builds the
// same strings from the gate revision or question id it is called with (never parsing a key) and
// only checks that a live anchor shows that revision or question, so a key and its arguments can
// never disagree about what they name.

func keyGate(run uuid.UUID, revision int64) string {
	return "gate:" + run.String() + ":" + strconv.FormatInt(revision, 10)
}

func keyQuestion(run uuid.UUID, questionID string) string {
	return "question:" + run.String() + ":" + questionID
}

func keyNotification(id uuid.UUID) string         { return "notif:" + id.String() }
func keyProgress(run uuid.UUID) string            { return "progress:" + run.String() }
func keyHealth(run uuid.UUID, flag string) string { return "health:" + run.String() + ":" + flag }
func keyTerminal(run uuid.UUID) string            { return "terminal:" + run.String() }
func keyAttention(run uuid.UUID) string           { return "attention:" + run.String() }
func keySwitch(run uuid.UUID) string              { return "switch:" + run.String() }

// deferItem names what a deferral row stands for: the class it belongs to, its dedupe key and the
// kind label the summary renders it by (a closed set per class, never user text).
type deferItem struct {
	class notifyClass
	key   string
	kind  string
}

// threadDeferItem is the deferral row of a run's thread line: a terminal reply is terminal:<run>
// whatever its class (an outcome, or an attention terminal such as a scope-capped completion), a
// park or hold that needs the owner is attention:<run>, and a self-resuming pause is progress:<run>.
func threadDeferItem(rc store.GetSlackRunContextRow, pp *publicationPark, c notifyClass) deferItem {
	kind := rc.Status
	if pp != nil {
		kind = pp.kind()
	}
	switch {
	case isTerminalStatus(rc.Status):
		return deferItem{c, keyTerminal(rc.ID), kind}
	case c == classAttention:
		return deferItem{c, keyAttention(rc.ID), kind}
	default:
		return deferItem{c, keyProgress(rc.ID), kind}
	}
}

// deferVerdict is what a deferral statement's outcome means for the post it replaces.
type deferVerdict int

const (
	// deferWritten: the row was written (or refreshed). The post waits.
	deferWritten deferVerdict = iota
	// deferHeld: the item is already deferred or already settled (no row came back), or the
	// outcome of the statement is unknown (it may have committed). The post waits, and nothing is
	// posted: a lost line is recoverable from the card, the thread and the web, a duplicate is not.
	deferHeld
	// deferPost: the statement provably changed nothing, so the post goes out as today (fail
	// loud, PRD #4849 D12).
	deferPost
)

// holds reports whether the post must not be made.
func (v deferVerdict) holds() bool { return v != deferPost }

// classifyDeferError is the verdict of a deferral statement that returned err (nil = a row came
// back).
//
//   - nil: deferWritten.
//   - pgx.ErrNoRows (a repeated decision key, or an already-settled notification): deferHeld.
//   - an error proven to have changed nothing: deferPost. That is a failure to get or open a
//     connection (a *pgconn.ConnectError, a closed pool, a failure pgconn says is safe to retry
//     because nothing was sent) and a server rejection that rolled the statement back: SQLSTATE
//     class 22 (data), 23 (constraint) or 42 (syntax or access rule), or 40001 / 40P01
//     (serialization failure, deadlock).
//   - anything else is an unknown outcome and holds: 40003 (statement completion unknown), any other
//     class 40, a connection lost after the statement was sent, class 08 / 53 / 57 / 58 / XX, and a
//     context that ended before the pool handed out a connection (the plain context error, which is
//     not pgconn.SafeToRetry; TestClassifyDeferError pins both context errors to a hold). A context
//     that ends after the connection was acquired and before the statement is sent is reported by
//     pgconn as "context already done", which IS safe to retry, so that case posts; the post is made
//     under the same context, and a request on an ended context is never sent (observed against a
//     real pool and server; no test covers it).
func classifyDeferError(err error) deferVerdict {
	switch {
	case err == nil:
		return deferWritten
	case errors.Is(err, pgx.ErrNoRows):
		return deferHeld
	case deferProvedUnchanged(err):
		return deferPost
	default:
		return deferHeld
	}
}

// closedPoolMessage is the error a closed pgxpool returns from Acquire (puddle.ErrClosedPool, the
// dependency pgxpool wraps). The text is matched rather than the value so this package takes no
// direct dependency on puddle; TestDeferErrorClosedPoolIsTheRealPoolsError pins it to a real pool.
const closedPoolMessage = "closed pool"

// deferProvedUnchanged reports whether err proves the deferral statement changed nothing.
func deferProvedUnchanged(err error) bool {
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if e.Error() == closedPoolMessage {
			return true
		}
	}
	if pgconn.SafeToRetry(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case strings.HasPrefix(pgErr.Code, "22"), strings.HasPrefix(pgErr.Code, "23"), strings.HasPrefix(pgErr.Code, "42"):
			return true
		case pgErr.Code == "40001", pgErr.Code == "40P01":
			return true
		}
	}
	return false
}

// windowEndOf is a row's window_end: the end of the quiet window, or NULL for the zero time (a
// digest row waits for no window).
func windowEndOf(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

// deferRunItem writes one informational or decision row bound to a run, on the given route, and
// reports what to do with the post. windowEnd is the zero time for a digest row. The statement
// carries no deadline of its own: it runs on the single drain goroutine.
func (n *Notifier) deferRunItem(ctx context.Context, qs QuietStore, userID, runID uuid.UUID, it deferItem, route string, windowEnd time.Time) deferVerdict {
	_, err := qs.DeferSlackItem(ctx, store.DeferSlackItemParams{
		UserID:    userID,
		RunID:     pgtype.UUID{Bytes: runID, Valid: runID != uuid.Nil},
		Class:     it.class.String(),
		ItemKey:   it.key,
		Route:     route,
		Kind:      it.kind,
		WindowEnd: windowEndOf(windowEnd),
	})
	return n.logDeferVerdict(classifyDeferError(err), err)
}

// logDeferVerdict logs the outcomes that need a trace: an unknown outcome (nothing was posted) and a
// proven-unchanged failure (the post goes out as today).
func (n *Notifier) logDeferVerdict(v deferVerdict, err error) deferVerdict {
	switch {
	case err == nil, errors.Is(err, pgx.ErrNoRows):
	case v == deferPost:
		n.logf("defer item (nothing written, posting as today)", err)
	default:
		n.logf("defer item (outcome unknown, nothing posted)", err)
	}
	return v
}

// infoPost is the quiet-hours gate of one informational thread post. op is what sendAnchored runs in
// place of the post: nothing when Card only holds it back, the deferral when the owner is inside a
// quiet window, the post otherwise. Because it is the op, a row is written only where PostBlocks
// would have run: never on an Undeliverable, Unknown or Mismatch verdict, and never on the
// replayed or already-announced paths that do not send.
type infoPost struct {
	n    *Notifier
	view viewFn
	rc   store.GetSlackRunContextRow
	item deferItem
	// held is #4849's Card only: the post is not made and no row is written.
	held bool
	// deferred is set by op when the post waits for the window to end (a row was written or was
	// already there, or the outcome is unknown and nothing was posted).
	deferred bool
}

func (n *Notifier) newInfoPost(view viewFn, rc store.GetSlackRunContextRow, it deferItem, held bool) *infoPost {
	return &infoPost{n: n, view: view, rc: rc, item: it, held: held}
}

// skipped reports whether the post was not made on purpose, by Card only or by a quiet window. It is
// what every marker that follows a delivered post is given, so nothing replays later.
func (p *infoPost) skipped() bool { return p.held || p.deferred }

// op wraps post.
func (p *infoPost) op(ctx context.Context, post func(channel string) error) func(string) error {
	return func(ch string) error {
		if p.held {
			return nil
		}
		if p.deferNow(ctx) {
			p.deferred = true
			return nil
		}
		return post(ch)
	}
}

// deferNow writes the deferral when the owner is inside a window and reports whether the post must
// not be made.
func (p *infoPost) deferNow(ctx context.Context) bool {
	qs, ok := p.n.quietStore()
	if !ok {
		return false
	}
	in, end := p.view().defers(p.item.class, p.n.now())
	if !in {
		return false
	}
	return p.n.deferRunItem(ctx, qs, p.rc.UserID, p.rc.ID, p.item, routeQuiet, end).holds()
}

// decisionDeferred is the quiet policy's verdict on posting a decision card now (the PRD's
// DecisionDeferred): hold = true means the card is not posted and the caller returns without posting
// or stamping the anchor, so the previous revision's card stays open. A decision waits only when the
// owner is inside a window AND opted in; outside a window it posts even when a pending row exists
// for the same key, so #4845's recovery and the retry pass can post it (the posted card then marks
// the row anchored). A repeated call for a deferred key writes nothing (no-op upsert), which is what
// makes every #4845 reconcile sweep inside a window harmless.
func (n *Notifier) decisionDeferred(ctx context.Context, view viewFn, rc store.GetSlackRunContextRow, it deferItem) (hold bool) {
	qs, ok := n.quietStore()
	if !ok {
		return false
	}
	v := view()
	if !v.quiet.decisions {
		return false
	}
	in, end := v.quiet.inWindow(n.now())
	if !in {
		return false
	}
	return n.deferRunItem(ctx, qs, rc.UserID, rc.ID, it, routeQuiet, end).holds()
}

// markGateAnchored consumes the pending row of the gate card just recorded on the anchor. The call
// is made only after SetSlackRunGateGenUnclaimed returned no error, and the statement itself
// requires a live anchor showing the revision. Its own error is logged and never fails the step: a
// row left pending is found again by the hourly anchor check.
func (n *Notifier) markGateAnchored(ctx context.Context, rc store.GetSlackRunContextRow) {
	qs, ok := n.quietStore()
	if !ok {
		return
	}
	if _, err := qs.MarkSlackDecisionAnchored(ctx, store.MarkSlackDecisionAnchoredParams{
		UserID: rc.UserID, ItemKey: keyGate(rc.ID, rc.GateRevision), RunID: rc.ID,
		GateRevision: pgtype.Int8{Int64: rc.GateRevision, Valid: true},
	}); err != nil {
		n.logf("mark deferred gate anchored", err)
	}
}

// markQuestionAnchored is markGateAnchored for the question card recorded by SetSlackRunQuestion.
func (n *Notifier) markQuestionAnchored(ctx context.Context, rc store.GetSlackRunContextRow, questionID string) {
	qs, ok := n.quietStore()
	if !ok {
		return
	}
	if _, err := qs.MarkSlackDecisionAnchored(ctx, store.MarkSlackDecisionAnchoredParams{
		UserID: rc.UserID, ItemKey: keyQuestion(rc.ID, questionID), RunID: rc.ID,
		QuestionID: pgconv.Text(questionID),
	}); err != nil {
		n.logf("mark deferred question anchored", err)
	}
}
