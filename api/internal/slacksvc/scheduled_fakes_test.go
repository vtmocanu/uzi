package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Fakes for the scheduler, the flush and the decision retry (PRD #4850): an in-memory store that
// keeps the semantics the notifier relies on (the claim's eligibility and ownership, the finishes,
// the rotation and backoff of the selections), a poster that runs the real in-poster pacer on a fake
// clock, and an environment that drives events by hand. The SQL of the statements is the store's own
// tests; nothing here needs a database.

// --- the store

type fsItem struct {
	id, user                uuid.UUID
	run                     pgtype.UUID
	class, key, route, kind string
	windowEnd, created      time.Time
	folded                  int32
	decisionState           string
	summarizedAt            time.Time
	claim                   uuid.UUID
	checkedAt, attemptedAt  time.Time
	attempts                int32
	firstFailed, lastFailed time.Time
	consumed                bool
	consumedBy              uuid.UUID
}

type fsSend struct {
	id, user, owner    uuid.UUID
	kind, slot, state  string
	attempts           int32
	claimedAt, started time.Time
	listed             []uuid.UUID
	overflowReported   int32
	overflowID         uuid.UUID // the counter row the started message read (uuid.Nil = none recorded: a legacy claim)
	consumedN          int
}

// tstzOrNull is a timestamptz that is NULL for the zero time (fake-store rows).
func tstzOrNull(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: !t.IsZero()}
}

func (it *fsItem) row() store.SlackDeferredItem {
	r := store.SlackDeferredItem{
		ID: it.id, UserID: it.user, RunID: it.run, Class: it.class, ItemKey: it.key, Route: it.route, Kind: it.kind,
		WindowEnd: tstzOrNull(it.windowEnd), Folded: it.folded, SummarizedAt: tstzOrNull(it.summarizedAt),
		CheckedAt: tstzOrNull(it.checkedAt), AttemptedAt: tstzOrNull(it.attemptedAt), Attempts: it.attempts,
		FirstFailedAt: tstzOrNull(it.firstFailed), LastFailedAt: tstzOrNull(it.lastFailed), CreatedAt: tstzOrNull(it.created),
	}
	if it.decisionState != "" {
		r.DecisionState = pgtype.Text{String: it.decisionState, Valid: true}
	}
	if it.consumed {
		r.ConsumedAt = tstzOrNull(it.created)
	}
	if it.claim != uuid.Nil {
		r.SummaryClaimID = pgtype.UUID{Bytes: it.claim, Valid: true}
	}
	return r
}

// fakeSched is a ScheduledStore (and SlackTZStore) over in-memory rows and claims.
type fakeSched struct {
	*fakePrefs
	now func() time.Time

	mu       sync.Mutex
	ctxRow   store.GetSlackNotifyContextRow
	ctxReads int
	// ctxByUser overrides ctxRow for an owner (the digest scan tests several owners).
	ctxByUser map[uuid.UUID]store.GetSlackNotifyContextRow
	// The daily digest's reads (digest_fakes below).
	digestOwners []fsDigestOwner
	finished     []fsFinished
	fires        []fsFire
	// startAppliedErr makes MarkSlackSendStarted apply and then fail, as a lost answer would.
	startAppliedErr error
	// claimBlocks makes ClaimAndOwnSlackSend wait for its context to end, as a claim waiting on a row
	// lock another transaction holds would.
	claimBlocks bool
	// startBlocks makes MarkSlackSendStarted wait for its context to end, as a start waiting on the
	// settings row lock of an open save would.
	startBlocks bool
	digestPages []uuid.UUID // the keyset cursor of every ListSlackDigestOwners call
	windows     []fsWindow  // the (after, upto] of every finished-runs and schedule-fires read
	items       []*fsItem
	sends       []*fsSend

	repairDeadline    time.Time // the deadline RepairSlackDeferredBound last saw
	repairHasDeadline bool
	titles            map[uuid.UUID]string
	// awaits says whether a decision row's run still awaits its key (the flush candidates join the
	// run in SQL); anchorShows says whether the run's live anchor shows the gate revision or the
	// question the arguments of MarkSlackDecisionAnchored name (its EXISTS arms).
	awaits      func(*fsItem) bool
	anchorShows func(a store.MarkSlackDecisionAnchoredParams) bool
	overBound   []uuid.UUID

	calls    []string
	flushLim []int32
	// flushReturned is what the last ClaimSlackFlushCandidates call returned.
	flushReturned []store.ClaimSlackFlushCandidatesRow
	recoverArgs   []store.RecoverSlackSendsParams
	// expiredArgs records every DeleteExpiredSlackDeferredItems call (the IncludeOverflow gate), and
	// expiredRows, when set, is the row count the nth (1-based) call reports.
	expiredArgs []store.DeleteExpiredSlackDeferredItemsParams
	expiredRows func(call int) int64
	tzSets      int
	tzRecords   int
	// hooks run at the start of the named call, before the store is touched; errs fail it.
	hooks map[string]func()
	errs  map[string]error
}

func newFakeSched(now func() time.Time, base *fakePrefs) *fakeSched {
	return &fakeSched{fakePrefs: base, now: now, titles: map[uuid.UUID]string{}, hooks: map[string]func(){}, errs: map[string]error{}}
}

var (
	_ ScheduledStore = (*fakeSched)(nil)
	_ SlackTZStore   = (*fakeSched)(nil)
)

func (f *fakeSched) enter(name string) error {
	if h := f.hooks[name]; h != nil {
		h()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	return f.errs[name]
}

// enterCtx is enter for a statement that must run on a live context, as the driver would: it is
// counted, and an ended context fails it before the store is touched. The finishes use it, so a
// finish run on the drain's own context after shutdown began is seen to fail.
func (f *fakeSched) enterCtx(ctx context.Context, name string) error {
	err := f.enter(name)
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return err
}

func (f *fakeSched) callCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

// add inserts a live row as a deferral statement would have.
func (f *fakeSched) add(user uuid.UUID, run uuid.UUID, class, key, kind string, windowEnd time.Time) *fsItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	it := &fsItem{id: uuid.New(), user: user, class: class, key: key, route: routeQuiet, kind: kind, windowEnd: windowEnd, created: f.now()}
	if run != uuid.Nil {
		it.run = pgtype.UUID{Bytes: run, Valid: true}
	}
	if class == "decision" {
		it.decisionState = "pending"
	}
	f.items = append(f.items, it)
	return it
}

func (f *fakeSched) item(key string) *fsItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.items) - 1; i >= 0; i-- {
		if f.items[i].key == key {
			return f.items[i]
		}
	}
	return nil
}

func (f *fakeSched) onlySend() *fsSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sends) != 1 {
		panic(fmt.Sprintf("want one send, have %d", len(f.sends)))
	}
	return f.sends[0]
}

func (f *fakeSched) live(user uuid.UUID, key string) *fsItem {
	for _, it := range f.items {
		if it.user == user && it.key == key && !it.consumed {
			return it
		}
	}
	return nil
}

// --- QuietStore

func (f *fakeSched) GetSlackNotifyContext(_ context.Context, user uuid.UUID) (store.GetSlackNotifyContextRow, error) {
	if err := f.enter("GetSlackNotifyContext"); err != nil {
		return store.GetSlackNotifyContextRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctxReads++
	if row, ok := f.ctxByUser[user]; ok {
		return row, nil
	}
	return f.ctxRow, nil
}

func (f *fakeSched) upsert(user uuid.UUID, run pgtype.UUID, class, key, route, kind string, windowEnd pgtype.Timestamptz) (uuid.UUID, bool, bool) {
	if it := f.live(user, key); it != nil {
		if it.class == "decision" || it.class == "overflow" {
			return uuid.Nil, false, false
		}
		it.created, it.windowEnd, it.kind, it.claim = f.now(), windowEnd.Time, kind, uuid.Nil
		return it.id, false, true
	}
	it := &fsItem{id: uuid.New(), user: user, run: run, class: class, key: key, route: route, kind: kind, windowEnd: windowEnd.Time, created: f.now()}
	if class == "decision" {
		it.decisionState = "pending"
	}
	f.items = append(f.items, it)
	return it.id, true, true
}

func (f *fakeSched) DeferSlackItem(_ context.Context, a store.DeferSlackItemParams) (store.DeferSlackItemRow, error) {
	if err := f.enter("DeferSlackItem"); err != nil {
		return store.DeferSlackItemRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id, inserted, ok := f.upsert(a.UserID, a.RunID, a.Class, a.ItemKey, a.Route, a.Kind, a.WindowEnd)
	if !ok {
		return store.DeferSlackItemRow{}, pgx.ErrNoRows
	}
	return store.DeferSlackItemRow{ID: id, Inserted: inserted}, nil
}

func (f *fakeSched) DeferSlackNotificationDurable(_ context.Context, a store.DeferSlackNotificationDurableParams) ([]store.DeferSlackNotificationDurableRow, error) {
	if err := f.enter("DeferSlackNotificationDurable"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id, inserted, ok := f.upsert(a.UserID, a.RunID, a.Class, a.ItemKey, a.Route, a.Kind, a.WindowEnd)
	if !ok {
		return nil, nil
	}
	return []store.DeferSlackNotificationDurableRow{{ID: id, Inserted: inserted}}, nil
}

// MarkSlackDecisionAnchored mirrors the statement (queries/slack_quiet.sql): the pending decision row
// of the user and key, of the run the argument names, whose key is the one the arguments build (the
// gate revision for a gate key or the question id for a question key, exactly one of them), and
// only while a live anchor of that run shows that revision or question.
func (f *fakeSched) MarkSlackDecisionAnchored(_ context.Context, a store.MarkSlackDecisionAnchoredParams) (int64, error) {
	if err := f.enter("MarkSlackDecisionAnchored"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	it := f.live(a.UserID, a.ItemKey)
	if it == nil || it.class != "decision" || it.decisionState != "pending" || !it.run.Valid || uuid.UUID(it.run.Bytes) != a.RunID {
		return 0, nil
	}
	var want string
	switch {
	case a.GateRevision.Valid && !a.QuestionID.Valid:
		want = keyGate(a.RunID, a.GateRevision.Int64)
	case a.QuestionID.Valid && !a.GateRevision.Valid:
		want = keyQuestion(a.RunID, a.QuestionID.String)
	default:
		return 0, nil // both arms or neither anchor nothing
	}
	if a.ItemKey != want || f.anchorShows == nil || !f.anchorShows(a) {
		return 0, nil
	}
	it.decisionState, it.consumed = "anchored", true
	return 1, nil
}

// GetSlackDeferredItemByKey mirrors the statement: the user's unconsumed row of the key first, else
// the newest consumed one, else pgx.ErrNoRows. errs["GetSlackDeferredItemByKey"] fails it.
func (f *fakeSched) GetSlackDeferredItemByKey(_ context.Context, a store.GetSlackDeferredItemByKeyParams) (store.SlackDeferredItem, error) {
	if err := f.enter("GetSlackDeferredItemByKey"); err != nil {
		return store.SlackDeferredItem{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var newest *fsItem
	for _, it := range f.items {
		if it.user != a.UserID || it.key != a.ItemKey {
			continue
		}
		if !it.consumed {
			return it.row(), nil
		}
		if newest == nil || !it.created.Before(newest.created) {
			newest = it
		}
	}
	if newest == nil {
		return store.SlackDeferredItem{}, pgx.ErrNoRows
	}
	return newest.row(), nil
}

// --- recovery, selection and claims

func (f *fakeSched) release(claim uuid.UUID, stamp bool) int {
	n := 0
	for _, it := range f.items {
		if it.claim == claim && !it.consumed {
			it.claim = uuid.Nil
			if stamp {
				it.attempts++
				it.lastFailed = f.now()
				if it.firstFailed.IsZero() {
					it.firstFailed = f.now()
				}
			}
			n++
		}
	}
	return n
}

// finishRows applies the posted / ambiguous row effects: consume what the claim owns, summarize the
// decisions it listed, subtract the reported overflow count (floor 0) from the counter row the
// message read (overflowID) and only while that row is still the owner's unconsumed overflow row of
// the send's route. A finish with no recorded id subtracts nothing; recovery (legacy true) resolves
// such a legacy claim to the owner's current overflow row of the route, as RecoverSlackSends does.
func (f *fakeSched) finishRows(s *fsSend, legacy bool) int {
	n := 0
	for _, it := range f.items {
		if it.claim == s.id && !it.consumed {
			it.consumed, it.consumedBy = true, s.id
			n++
		}
	}
	for _, id := range s.listed {
		for _, it := range f.items {
			if it.id == id && it.class == "decision" && it.summarizedAt.IsZero() {
				it.summarizedAt = f.now()
			}
		}
	}
	route := routeQuiet
	if s.kind == "digest" {
		route = "digest"
	}
	for _, it := range f.items {
		if it.user != s.user || it.class != "overflow" || it.consumed || it.route != route || s.overflowReported <= 0 {
			continue
		}
		if it.id == s.overflowID || (legacy && s.overflowID == uuid.Nil) {
			it.folded = max(it.folded-s.overflowReported, 0)
		}
	}
	s.consumedN = n
	return n
}

func (f *fakeSched) RecoverSlackSends(_ context.Context, a store.RecoverSlackSendsParams) (store.RecoverSlackSendsRow, error) {
	if err := f.enter("RecoverSlackSends"); err != nil {
		return store.RecoverSlackSendsRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recoverArgs = append(f.recoverArgs, a)
	var out store.RecoverSlackSendsRow
	for _, s := range f.sends {
		if s.state != "claimed" && s.state != "sending" {
			continue
		}
		since := s.claimedAt
		if !s.started.IsZero() {
			since = s.started
		}
		if s.owner == a.Boot && f.now().Sub(since) < time.Duration(a.StaleSecs)*time.Second {
			continue
		}
		if s.state == "claimed" {
			s.state = "failed_definite"
			out.FailedDefinite++
			out.Released += int32(f.release(s.id, false)) //nolint:gosec // G115: tiny test counts
		} else {
			s.state = "ambiguous"
			out.Ambiguous++
			out.Consumed += int32(f.finishRows(s, true)) //nolint:gosec // G115: tiny test counts
		}
	}
	return out, nil
}

func (f *fakeSched) ClaimSlackFlushCandidates(_ context.Context, lim int32) ([]store.ClaimSlackFlushCandidatesRow, error) {
	if err := f.enter("ClaimSlackFlushCandidates"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushLim = append(f.flushLim, lim)
	wend := func(it *fsItem) time.Time {
		if it.windowEnd.IsZero() {
			return it.created
		}
		return it.windowEnd
	}
	type per struct {
		user       uuid.UUID
		latest     time.Time
		checked    time.Time // the oldest check over the owner's candidates; year 1 when any is unchecked
		minChecked time.Time
		unchecked  bool
		rows       []*fsItem
	}
	byUser := map[uuid.UUID]*per{}
	var order []uuid.UUID
	for _, it := range f.items {
		cand := false
		switch {
		case it.route == routeQuiet && !it.consumed && it.claim == uuid.Nil && it.class != "decision" && it.class != "overflow":
			cand = true
		case it.class == "decision" && it.route == routeQuiet && it.summarizedAt.IsZero() && it.decisionState != "stale":
			cand = it.decisionState == "pending" || (f.awaits != nil && f.awaits(it))
		}
		if !cand {
			continue
		}
		p := byUser[it.user]
		if p == nil {
			p = &per{user: it.user, checked: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)}
			byUser[it.user] = p
			order = append(order, it.user)
		}
		if w := wend(it); w.After(p.latest) {
			p.latest = w
		}
		switch {
		case it.checkedAt.IsZero():
			p.unchecked = true
		case p.minChecked.IsZero() || it.checkedAt.Before(p.minChecked):
			p.minChecked = it.checkedAt
		}
		p.rows = append(p.rows, it)
	}
	// SQL ranks by min(COALESCE(checked_at, '-infinity')): any unchecked row ranks the owner first,
	// else its oldest check, whatever the rows' order.
	for _, p := range byUser {
		if !p.unchecked {
			p.checked = p.minChecked
		}
	}
	type pick struct {
		p       *per
		slotEnd time.Time
		slot    string
	}
	var picks []pick
	for _, u := range order {
		p := byUser[u]
		if p.latest.After(f.now()) {
			continue
		}
		slotEnd := p.latest.Truncate(time.Second)
		if slotEnd.Before(p.latest) {
			slotEnd = slotEnd.Add(time.Second)
		}
		slot := slotEnd.UTC().Format("2006-01-02T15:04:05Z")
		blocked := false
		for _, s := range f.sends {
			if s.user == u && s.kind == kindQuietFlush && s.slot == slot && (s.state != "failed_definite" || s.attempts >= 3) {
				blocked = true
			}
		}
		if !blocked {
			picks = append(picks, pick{p, slotEnd, slot})
		}
	}
	sort.SliceStable(picks, func(i, j int) bool {
		a, b := picks[i], picks[j]
		if !a.p.checked.Equal(b.p.checked) {
			return a.p.checked.Before(b.p.checked)
		}
		if !a.slotEnd.Equal(b.slotEnd) {
			return a.slotEnd.Before(b.slotEnd)
		}
		return a.p.user.String() < b.p.user.String()
	})
	if int(lim) < len(picks) {
		picks = picks[:lim]
	}
	var out []store.ClaimSlackFlushCandidatesRow
	for _, pk := range picks {
		for _, it := range pk.p.rows {
			it.checkedAt = f.now()
		}
		out = append(out, store.ClaimSlackFlushCandidatesRow{UserID: pk.p.user, Slot: pk.slot, SlotEnd: tstzOrNull(pk.slotEnd)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].SlotEnd.Time.Equal(out[j].SlotEnd.Time) {
			return out[i].SlotEnd.Time.Before(out[j].SlotEnd.Time)
		}
		return out[i].UserID.String() < out[j].UserID.String()
	})
	f.flushReturned = out
	return out, nil
}

func (f *fakeSched) ClaimAndOwnSlackSend(ctx context.Context, a store.ClaimAndOwnSlackSendParams) (store.ClaimAndOwnSlackSendRow, error) {
	if err := f.enter("ClaimAndOwnSlackSend"); err != nil {
		return store.ClaimAndOwnSlackSendRow{}, err
	}
	f.mu.Lock()
	blocks := f.claimBlocks
	f.mu.Unlock()
	if blocks {
		<-ctx.Done()
		return store.ClaimAndOwnSlackSendRow{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var s *fsSend
	for _, x := range f.sends {
		if x.user == a.UserID && x.kind == a.Kind && x.slot == a.Slot {
			s = x
		}
	}
	switch {
	case s == nil:
		s = &fsSend{id: uuid.New(), user: a.UserID, kind: a.Kind, slot: a.Slot, state: "claimed", attempts: 1, owner: a.Boot, claimedAt: f.now()}
		f.sends = append(f.sends, s)
	case s.state == "failed_definite" && s.attempts < 3:
		s.state, s.attempts, s.owner, s.claimedAt, s.started, s.listed, s.overflowReported, s.overflowID = "claimed", s.attempts+1, a.Boot, f.now(), time.Time{}, nil, 0, uuid.Nil
	default:
		return store.ClaimAndOwnSlackSendRow{}, pgx.ErrNoRows
	}
	route := routeQuiet
	if a.Kind == "digest" {
		route = "digest"
	}
	var owned []uuid.UUID
	for _, it := range f.items {
		if it.user == a.UserID && it.route == route && !it.consumed && it.claim == uuid.Nil &&
			it.class != "decision" && it.class != "overflow" && (it.windowEnd.IsZero() || !it.windowEnd.After(a.SlotEnd.Time)) {
			it.claim = s.id
			owned = append(owned, it.id)
		}
	}
	if owned == nil {
		owned = []uuid.UUID{}
	}
	return store.ClaimAndOwnSlackSendRow{ClaimID: s.id, Attempts: s.attempts, ClaimedAt: tstzOrNull(s.claimedAt), OwnedIds: owned}, nil
}

func (f *fakeSched) ListSlackOwnedItems(_ context.Context, claim uuid.UUID) ([]store.ListSlackOwnedItemsRow, error) {
	if err := f.enter("ListSlackOwnedItems"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ListSlackOwnedItemsRow
	add := func(it *fsItem) {
		out = append(out, store.ListSlackOwnedItemsRow{
			ID: it.id, RunID: it.run, Class: it.class, ItemKey: it.key, Route: it.route, Kind: it.kind,
			WindowEnd: tstzOrNull(it.windowEnd), Folded: it.folded, CreatedAt: tstzOrNull(it.created),
		})
	}
	for _, it := range f.items {
		if it.claim == claim && !it.consumed {
			add(it)
		}
	}
	for _, s := range f.sends {
		if s.id != claim {
			continue
		}
		route := routeQuiet
		if s.kind == "digest" {
			route = "digest"
		}
		for _, it := range f.items {
			if it.user == s.user && it.class == "overflow" && !it.consumed && it.folded > 0 && it.route == route {
				add(it)
			}
		}
	}
	return out, nil
}

func (f *fakeSched) ListSlackSummaryDecisions(_ context.Context, a store.ListSlackSummaryDecisionsParams) ([]store.SlackDeferredItem, error) {
	if err := f.enter("ListSlackSummaryDecisions"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.SlackDeferredItem
	for _, it := range f.items {
		if it.user != a.UserID || it.class != "decision" || it.route != routeQuiet {
			continue
		}
		pending := it.decisionState == "pending" && !it.consumed
		anchored := it.decisionState == "anchored" && it.summarizedAt.IsZero()
		if !pending && !anchored {
			continue
		}
		if !it.windowEnd.IsZero() && it.windowEnd.After(a.SlotEnd.Time) {
			continue
		}
		out = append(out, it.row())
	}
	return out, nil
}

func (f *fakeSched) GetSlackSummaryNotificationTitle(_ context.Context, a store.GetSlackSummaryNotificationTitleParams) (string, error) {
	if err := f.enter("GetSlackSummaryNotificationTitle"); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.titles[a.ID]; ok {
		return t, nil
	}
	return "", pgx.ErrNoRows
}

// --- the finishes

// digestFenceHolds is the settings fence of MarkSlackSendStarted / FinishSlackSendSkipped: with
// fence false it always holds; otherwise the send owner's stored digest settings (the context row
// GetSlackNotifyContext serves) must still equal the fenced values. Called with f.mu held.
func (f *fakeSched) digestFenceHolds(id uuid.UUID, fence bool, at pgtype.Time, setAt pgtype.Timestamptz, tz string) bool {
	if !fence {
		return true
	}
	var user uuid.UUID
	for _, s := range f.sends {
		if s.id == id {
			user = s.user
		}
	}
	row, ok := f.ctxByUser[user]
	if !ok {
		row = f.ctxRow
	}
	return row.DigestAt == at && row.DigestSetAt.Valid == setAt.Valid && row.DigestSetAt.Time.Equal(setAt.Time) && row.FencedTz == tz
}

func (f *fakeSched) fenced(id, boot uuid.UUID, state string) *fsSend {
	for _, s := range f.sends {
		if s.id == id && s.owner == boot && s.state == state {
			return s
		}
	}
	return nil
}

func (f *fakeSched) MarkSlackSendStarted(ctx context.Context, a store.MarkSlackSendStartedParams) (int64, error) {
	if err := f.enter("MarkSlackSendStarted"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	blocks := f.startBlocks
	f.mu.Unlock()
	if blocks {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "claimed")
	if s == nil || !f.digestFenceHolds(a.ID, a.FenceDigest, a.FenceDigestAt, a.FenceDigestSetAt, a.FenceTz) {
		return 0, nil
	}
	s.state, s.started, s.listed, s.overflowReported = "sending", f.now(), a.ListedDecisions, a.OverflowReported
	s.overflowID = uuid.Nil
	if a.OverflowItemID.Valid {
		s.overflowID = a.OverflowItemID.Bytes
	}
	if f.startAppliedErr != nil {
		return 0, f.startAppliedErr // the statement committed, its answer was lost
	}
	return 1, nil
}

func (f *fakeSched) FinishSlackSendSkipped(ctx context.Context, a store.FinishSlackSendSkippedParams) (store.FinishSlackSendSkippedRow, error) {
	if err := f.enterCtx(ctx, "FinishSlackSendSkipped"); err != nil {
		return store.FinishSlackSendSkippedRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "claimed")
	if s == nil || !f.digestFenceHolds(a.ID, a.FenceDigest, a.FenceDigestAt, a.FenceDigestSetAt, a.FenceTz) {
		return store.FinishSlackSendSkippedRow{}, nil
	}
	s.state = a.State
	if a.Release {
		return store.FinishSlackSendSkippedRow{Fenced: 1, Released: int32(f.release(s.id, false))}, nil //nolint:gosec // G115: tiny test counts
	}
	n := 0
	for _, it := range f.items {
		if it.claim == s.id && !it.consumed {
			it.consumed, it.consumedBy = true, s.id
			n++
		}
	}
	return store.FinishSlackSendSkippedRow{Fenced: 1, Consumed: int32(n)}, nil
}

func (f *fakeSched) FinishSlackSendFailedBeforeCall(ctx context.Context, a store.FinishSlackSendFailedBeforeCallParams) (store.FinishSlackSendFailedBeforeCallRow, error) {
	if err := f.enterCtx(ctx, "FinishSlackSendFailedBeforeCall"); err != nil {
		return store.FinishSlackSendFailedBeforeCallRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "claimed")
	if s == nil {
		return store.FinishSlackSendFailedBeforeCallRow{}, nil
	}
	s.state = "failed_definite"
	return store.FinishSlackSendFailedBeforeCallRow{Fenced: 1, Released: int32(f.release(s.id, false))}, nil //nolint:gosec // G115: tiny test counts
}

func (f *fakeSched) FinishSlackSendPosted(ctx context.Context, a store.FinishSlackSendPostedParams) (store.FinishSlackSendPostedRow, error) {
	if err := f.enterCtx(ctx, "FinishSlackSendPosted"); err != nil {
		return store.FinishSlackSendPostedRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "sending")
	if s == nil {
		return store.FinishSlackSendPostedRow{}, nil
	}
	s.state = "posted"
	return store.FinishSlackSendPostedRow{Fenced: 1, Consumed: int32(f.finishRows(s, false))}, nil //nolint:gosec // G115: tiny test counts
}

func (f *fakeSched) FinishSlackSendAmbiguous(ctx context.Context, a store.FinishSlackSendAmbiguousParams) (store.FinishSlackSendAmbiguousRow, error) {
	if err := f.enterCtx(ctx, "FinishSlackSendAmbiguous"); err != nil {
		return store.FinishSlackSendAmbiguousRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "sending")
	if s == nil {
		return store.FinishSlackSendAmbiguousRow{}, nil
	}
	s.state = "ambiguous"
	return store.FinishSlackSendAmbiguousRow{Fenced: 1, Consumed: int32(f.finishRows(s, false))}, nil //nolint:gosec // G115: tiny test counts
}

func (f *fakeSched) FinishSlackSendFailedDefinite(ctx context.Context, a store.FinishSlackSendFailedDefiniteParams) (store.FinishSlackSendFailedDefiniteRow, error) {
	if err := f.enterCtx(ctx, "FinishSlackSendFailedDefinite"); err != nil {
		return store.FinishSlackSendFailedDefiniteRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "sending")
	if s == nil {
		return store.FinishSlackSendFailedDefiniteRow{}, nil
	}
	s.state = "failed_definite"
	return store.FinishSlackSendFailedDefiniteRow{Fenced: 1, Released: int32(f.release(s.id, true))}, nil //nolint:gosec // G115: tiny test counts
}

func (f *fakeSched) ReleaseSlackSendUnsent(ctx context.Context, a store.ReleaseSlackSendUnsentParams) (store.ReleaseSlackSendUnsentRow, error) {
	if err := f.enterCtx(ctx, "ReleaseSlackSendUnsent"); err != nil {
		return store.ReleaseSlackSendUnsentRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.fenced(a.ID, a.Boot, "sending")
	if s == nil {
		s = f.fenced(a.ID, a.Boot, "claimed")
	}
	if s == nil {
		return store.ReleaseSlackSendUnsentRow{}, nil
	}
	s.state = "failed_definite"
	s.attempts = max(s.attempts-1, 0)
	return store.ReleaseSlackSendUnsentRow{Fenced: 1, Released: int32(f.release(s.id, false))}, nil //nolint:gosec // G115: tiny test counts
}

// --- decisions

// flushSlotEndLocked mirrors ClaimPendingSlackDecisions' flush_slot_end: the owner's flush slot end
// when its flush is due and claimable now (ClaimSlackFlushCandidates' candidate, slot and claim
// rules), else the zero time. The caller holds mu.
func (f *fakeSched) flushSlotEndLocked(owner uuid.UUID) time.Time {
	var latest time.Time
	found := false
	for _, it := range f.items {
		if it.user != owner {
			continue
		}
		cand := false
		switch {
		case it.route == routeQuiet && !it.consumed && it.claim == uuid.Nil && it.class != "decision" && it.class != "overflow":
			cand = true
		case it.class == "decision" && it.route == routeQuiet && it.summarizedAt.IsZero() && it.decisionState != "stale":
			cand = it.decisionState == "pending" || (f.awaits != nil && f.awaits(it))
		}
		if !cand {
			continue
		}
		w := it.windowEnd
		if w.IsZero() {
			w = it.created
		}
		if !found || w.After(latest) {
			latest, found = w, true
		}
	}
	if !found || latest.After(f.now()) {
		return time.Time{}
	}
	slotEnd := latest.Truncate(time.Second)
	if slotEnd.Before(latest) {
		slotEnd = slotEnd.Add(time.Second)
	}
	slot := slotEnd.UTC().Format("2006-01-02T15:04:05Z")
	for _, sd := range f.sends {
		if sd.user == owner && sd.kind == kindQuietFlush && sd.slot == slot && (sd.state != "failed_definite" || sd.attempts >= 3) {
			return time.Time{}
		}
	}
	return slotEnd
}

func (f *fakeSched) ClaimPendingSlackDecisions(_ context.Context, lim int32) ([]store.ClaimPendingSlackDecisionsRow, error) {
	if err := f.enter("ClaimPendingSlackDecisions"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var cand []*fsItem
	for _, it := range f.items {
		if it.class != "decision" || it.decisionState != "pending" || it.consumed {
			continue
		}
		if !it.lastFailed.IsZero() {
			back := time.Duration(min(1<<min(max(it.attempts-1, 0), 4), 15)) * time.Minute
			if !it.lastFailed.Before(f.now().Add(-back)) {
				continue
			}
		}
		cand = append(cand, it)
	}
	sort.SliceStable(cand, func(i, j int) bool {
		a, b := cand[i], cand[j]
		if !a.checkedAt.Equal(b.checkedAt) {
			return a.checkedAt.Before(b.checkedAt) // the zero time (never checked) sorts first
		}
		return a.created.Before(b.created)
	})
	if int(lim) < len(cand) {
		cand = cand[:lim]
	}
	var out []store.ClaimPendingSlackDecisionsRow
	for _, it := range cand {
		it.checkedAt = f.now()
		out = append(out, store.ClaimPendingSlackDecisionsRow{
			ID: it.id, UserID: it.user, RunID: it.run, ItemKey: it.key, Kind: it.kind, WindowEnd: tstzOrNull(it.windowEnd),
			CreatedAt: tstzOrNull(it.created), Attempts: it.attempts, AttemptedAt: tstzOrNull(it.attemptedAt),
			FirstFailedAt: tstzOrNull(it.firstFailed), LastFailedAt: tstzOrNull(it.lastFailed),
			FlushSlotEnd: tstzOrNull(f.flushSlotEndLocked(it.user)),
		})
	}
	return out, nil
}

func (f *fakeSched) RecordSlackDeferredFailure(_ context.Context, ids []uuid.UUID) (int64, error) {
	if err := f.enter("RecordSlackDeferredFailure"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, it := range f.items {
		for _, id := range ids {
			if it.id == id && !it.consumed {
				it.attempts++
				it.lastFailed = f.now()
				if it.firstFailed.IsZero() {
					it.firstFailed = f.now()
				}
				n++
			}
		}
	}
	return n, nil
}

func (f *fakeSched) SetSlackDecisionAttempted(_ context.Context, a store.SetSlackDecisionAttemptedParams) (store.SetSlackDecisionAttemptedRow, error) {
	if err := f.enter("SetSlackDecisionAttempted"); err != nil {
		return store.SetSlackDecisionAttemptedRow{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.items {
		if it.id == a.ID && it.user == a.UserID && it.class == "decision" && it.decisionState == "pending" && !it.consumed {
			if a.Retry && !it.lastFailed.IsZero() {
				back := time.Duration(min(1<<min(max(it.attempts-1, 0), 4), 15)) * time.Minute
				if !it.lastFailed.Before(f.now().Add(-back)) {
					break // inside its backoff: no row
				}
			}
			prev := it.attemptedAt
			it.attemptedAt = f.now()
			return store.SetSlackDecisionAttemptedRow{PreviousAttemptedAt: tstzOrNull(prev), AttemptedAt: tstzOrNull(it.attemptedAt)}, nil
		}
	}
	return store.SetSlackDecisionAttemptedRow{}, pgx.ErrNoRows
}

func (f *fakeSched) RestoreSlackDecisionAttempted(_ context.Context, a store.RestoreSlackDecisionAttemptedParams) (int64, error) {
	if err := f.enter("RestoreSlackDecisionAttempted"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.items {
		if it.id == a.ID && it.user == a.UserID && it.class == "decision" && it.attemptedAt.Equal(a.Stamped.Time) {
			it.attemptedAt = a.Previous.Time
			return 1, nil
		}
	}
	return 0, nil
}

func (f *fakeSched) MarkSlackDecisionStale(_ context.Context, a store.MarkSlackDecisionStaleParams) (int64, error) {
	if err := f.enter("MarkSlackDecisionStale"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.items {
		if it.id != a.ID || it.user != a.UserID || it.class != "decision" {
			continue
		}
		switch it.decisionState {
		case "pending":
			it.decisionState, it.consumed = "stale", true
			return 1, nil
		case "anchored":
			if it.summarizedAt.IsZero() {
				it.summarizedAt = f.now()
			}
			return 1, nil
		}
	}
	return 0, nil
}

// --- maintenance

func (f *fakeSched) MarkStaleSlackDecisions(context.Context) (store.MarkStaleSlackDecisionsRow, error) {
	return store.MarkStaleSlackDecisionsRow{}, f.enter("MarkStaleSlackDecisions")
}

func (f *fakeSched) ListSlackUsersOverDeferredBound(context.Context, int32) ([]uuid.UUID, error) {
	if err := f.enter("ListSlackUsersOverDeferredBound"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uuid.UUID(nil), f.overBound...), nil
}

func (f *fakeSched) RepairSlackDeferredBound(ctx context.Context, _ uuid.UUID) (int32, error) {
	f.mu.Lock()
	f.repairDeadline, f.repairHasDeadline = ctx.Deadline()
	f.mu.Unlock()
	return 0, f.enter("RepairSlackDeferredBound")
}

func (f *fakeSched) DeleteConsumedSlackDeferredItems(context.Context, int32) (int64, error) {
	return 0, f.enter("DeleteConsumedSlackDeferredItems")
}

func (f *fakeSched) DeleteExpiredSlackDeferredItems(_ context.Context, a store.DeleteExpiredSlackDeferredItemsParams) (int64, error) {
	err := f.enter("DeleteExpiredSlackDeferredItems")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expiredArgs = append(f.expiredArgs, a)
	if err != nil || f.expiredRows == nil {
		return 0, err
	}
	return f.expiredRows(len(f.expiredArgs)), nil
}

// expiredIncludeOverflow is the IncludeOverflow flag of each DeleteExpiredSlackDeferredItems call, in order.
func (f *fakeSched) expiredIncludeOverflow() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]bool, len(f.expiredArgs))
	for i, a := range f.expiredArgs {
		out[i] = a.IncludeOverflow
	}
	return out
}

// --- SlackTZStore

func (f *fakeSched) SetUserSlackTZ(context.Context, store.SetUserSlackTZParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tzSets++
	return 1, nil
}

func (f *fakeSched) RecordSlackTZAttempt(context.Context, store.RecordSlackTZAttemptParams) (pgtype.Timestamptz, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tzRecords++
	return tstzOrNull(f.now()), nil
}

// --- the poster

type schedReq struct {
	kind      string // "blocks" (Post/PostBlocks) or "summary" (PostScheduled)
	channel   string
	thread    string
	start     time.Time
	ret       time.Time
	paced     bool
	broadcast bool // a PostThreadBroadcast (kind is still "blocks")
	fallback  string
	text      string // the section text of the blocks
	contextTx string
}

// fakeScheduledPoster is a Poster and ScheduledPoster whose requests run the real in-poster pacer on a fake
// clock: a token read before the pacer (tokenDelay), then the request, which takes `took` on the
// clock. Every request is recorded with the instants it started and returned.
type fakeScheduledPoster struct {
	*parityPoster
	b          *SlackBudget
	clock      *budgetClock
	took       time.Duration
	tokenDelay func(kind string) time.Duration
	// summaryErr fails the nth (1-based) PostScheduled request after it was made.
	summaryErr func(call int) error

	mu      sync.Mutex
	reqs    []schedReq
	lookups atomic.Int64
	tzFn    func() (string, error)
}

var (
	_ ScheduledPoster = (*fakeScheduledPoster)(nil)
	_ userTZLooker    = (*fakeScheduledPoster)(nil)
)

func (p *fakeScheduledPoster) token(kind string) {
	if p.tokenDelay != nil {
		p.clock.advance(p.tokenDelay(kind))
	}
}

func (p *fakeScheduledPoster) record(r schedReq) {
	p.mu.Lock()
	p.reqs = append(p.reqs, r)
	p.mu.Unlock()
}

func (p *fakeScheduledPoster) requests(kind string) []schedReq {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []schedReq
	for _, r := range p.reqs {
		if kind == "" || r.kind == kind {
			out = append(out, r)
		}
	}
	return out
}

// PostBlocks is the production poster's Post/PostBlocks: the token read, then the request inside the
// pacer when ctx is marked; its result feeds the Retry-After hold (Observe) and the context's
// failed-post slot (notePacedPost), exactly where slackPoster does.
func (p *fakeScheduledPoster) PostBlocks(ctx context.Context, ch, thread, fallback string, blks []slack.Block) (string, error) {
	return p.postBlocks(ctx, ch, thread, fallback, blks, false)
}

// PostThreadBroadcast is PostBlocks with reply_broadcast: the same request kind, pacing and token
// read, recorded with broadcast set.
func (p *fakeScheduledPoster) PostThreadBroadcast(ctx context.Context, ch, thread, fallback string, blks []slack.Block) (string, error) {
	return p.postBlocks(ctx, ch, thread, fallback, blks, true)
}

func (p *fakeScheduledPoster) postBlocks(ctx context.Context, ch, thread, fallback string, blks []slack.Block, broadcast bool) (ts string, rerr error) {
	defer func() { notePacedPost(ctx, rerr) }()
	p.token("blocks")
	var err error
	_, section := blockSummary(blks)
	send := func() error {
		start := p.clock.now()
		p.clock.advance(p.took)
		if broadcast {
			ts, err = p.parityPoster.PostThreadBroadcast(ctx, ch, thread, fallback, blks)
		} else {
			ts, err = p.parityPoster.PostBlocks(ctx, ch, thread, fallback, blks)
		}
		p.record(schedReq{kind: "blocks", channel: ch, thread: thread, start: start, ret: p.clock.now(), paced: scheduledPacingMarked(ctx), broadcast: broadcast, fallback: fallback, text: section})
		p.b.Observe(MethodChatPostMessage, err)
		return err
	}
	if scheduledPacingMarked(ctx) {
		if perr := p.b.paceCall(ctx, ch, slackPriority(ctx), send); perr != nil && errors.Is(perr, ErrScheduledPaceRefused) {
			return "", perr
		}
		return ts, err
	}
	_ = send()
	return ts, err
}

func (p *fakeScheduledPoster) ScheduledReady(channel string, prio Priority, n int) (bool, time.Time) {
	return p.b.ScheduledReady(channel, prio, n)
}

func (p *fakeScheduledPoster) ScheduledNotBefore(channel string) time.Time {
	return p.b.ScheduledNotBefore(channel)
}

func (p *fakeScheduledPoster) PostScheduled(ctx context.Context, ch, fallback string, blks []slack.Block) (string, error) {
	p.token("summary")
	var ts string
	_, section := blockSummary(blks)
	ctxTx := contextText(blks)
	var rerr error
	send := func() error {
		start := p.clock.now()
		p.clock.advance(p.took)
		n := len(p.requests("summary")) + 1
		p.record(schedReq{kind: "summary", channel: ch, start: start, ret: p.clock.now(), paced: true, fallback: fallback, text: section, contextTx: ctxTx})
		if p.summaryErr != nil {
			if e := p.summaryErr(n); e != nil {
				return e
			}
		}
		p.mu.Lock()
		p.tsSeq++
		ts = fmt.Sprintf("sum%d", p.tsSeq)
		p.mu.Unlock()
		return nil
	}
	rerr = p.b.paceCall(ctx, ch, slackPriority(ctx), send)
	if rerr != nil {
		var se *SendError
		if !errors.As(rerr, &se) {
			rerr = &SendError{Outcome: classifySend(rerr, !errors.Is(rerr, ErrScheduledPaceRefused)), Err: rerr}
		}
		return "", rerr
	}
	return ts, nil
}

func (p *fakeScheduledPoster) LookupUserTZ(context.Context, string) (string, error) {
	p.lookups.Add(1)
	if p.tzFn != nil {
		return p.tzFn()
	}
	return "Europe/Bucharest", nil
}

// --- the environment

type schedTimer struct {
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

// schedEnv is a parity run (its own store and notifier, the anchor seeded) wired for the scheduler:
// a fakeSched over the run's anchor, a fakeScheduledPoster on the fake clock, and a scheduler whose timers
// and sleeps run on that clock.
type schedEnv struct {
	*parityRun
	t      *testing.T
	fs     *fakeSched
	sp     *fakeScheduledPoster
	clock  *budgetClock
	b      *SlackBudget
	s      *scheduler
	boot   uuid.UUID
	timers []*schedTimer
}

type schedOpts struct {
	mode parityMode
	row  store.GetSlackNotifyContextRow
	now  time.Time
	// unpaced gives the poster no budget (every post is ready and none is spaced).
	unpaced bool
	took    time.Duration
}

func newSchedEnv(t *testing.T, o schedOpts) *schedEnv {
	t.Helper()
	if o.mode == "" {
		o.mode = parityCard
	}
	e := &schedEnv{t: t, boot: uuid.New(), clock: &budgetClock{t: o.now}}
	e.b = newSlackBudget(e.clock.now)
	e.b.sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.clock.advance(d)
		return nil
	}
	budget := e.b
	if o.unpaced {
		budget = nil
	}
	fp := &parityPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U1": "D1", "U2": "D2"}}}
	e.sp = &fakeScheduledPoster{parityPoster: fp, b: budget, clock: e.clock, took: o.took}
	run := newParityRun(t, o.mode, 0, parityRunSpec{label: "sched", noStart: true}, fp, func(n *Notifier) {
		base := &fakePrefs{live: liveOf(t, n.store), row: pingPrefsRow()}
		e.fs = newFakeSched(e.clock.now, base)
		e.fs.ctxRow = o.row
		WithNotifyPrefs(e.fs)(n)
		WithBootID(e.boot)(n)
		n.cards.now = e.clock.now
		n.poster = e.sp
	})
	e.parityRun = run
	run.ls.row = &store.SlackRunMessage{RunID: run.id, ChannelID: "D1", RootTs: "root"}
	e.fs.anchorShows = e.anchorShows
	e.fs.awaits = func(it *fsItem) bool { return e.awaiting(it.key) }
	e.s = e.n.newScheduler()
	if e.s == nil {
		t.Fatal("the scheduler must be on with a boot id, a ScheduledStore and a ScheduledPoster")
	}
	e.n.sched = e.s
	e.s.sleep = e.b.sleep
	e.s.afterFunc = func(d time.Duration, f func()) func() bool {
		tm := &schedTimer{at: e.clock.now().Add(d), f: f}
		e.timers = append(e.timers, tm)
		return func() bool { was := !tm.stopped && !tm.fired; tm.stopped = true; return was }
	}
	return e
}

// anchorShows is MarkSlackDecisionAnchored's EXISTS check over the run's anchor: not invalidated, and
// carrying the gate card at the revision the arguments give (with no question) or the question card
// of the question id they give (with no revision).
func (e *schedEnv) anchorShows(a store.MarkSlackDecisionAnchoredParams) bool {
	r := e.ls.row
	if r == nil || r.RunID != a.RunID || r.DeliveryInvalidatedAt.Valid {
		return false
	}
	switch {
	case a.GateRevision.Valid && !a.QuestionID.Valid:
		return r.GateTs.Valid && r.GateTs.String != "" && r.GateRevision.Valid && r.GateRevision.Int64 == a.GateRevision.Int64
	case a.QuestionID.Valid && !a.GateRevision.Valid:
		return r.QuestionTs.Valid && r.QuestionTs.String != "" && r.QuestionID.Valid && r.QuestionID.String == a.QuestionID.String
	}
	return false
}

func (e *schedEnv) awaiting(key string) bool { return awaitingDecision(e.ls.crossCheckRun, key) }

// setRun moves the run (its identity row and its Slack context) to a state.
func (e *schedEnv) setRun(status string, gateRev int64, openQuestion string) {
	e.rc.Status, e.rc.GateRevision = status, gateRev
	e.ls.crossCheckRun = store.Run{ID: e.id, UserID: parityUser, Status: status, GateRevision: gateRev,
		OpenQuestionID: pgtype.Text{String: openQuestion, Valid: openQuestion != ""}}
}

// gate stages a plan gate at revision rev awaiting approval.
func (e *schedEnv) gate(rev int64) {
	e.rc.PlanMd = txt(parityPlanV1)
	e.ls.planCount = 1
	e.setRun("awaiting_approval", rev, "")
}

// question stages an open question.
func (e *schedEnv) question(id string) {
	e.ls.question = questionJSON(e.t, id, runquestion.Item{Header: "Storage backend", Question: "Which store should the cache use?"})
	e.setRun("awaiting_input", 0, id)
}

func (e *schedEnv) drain() {
	e.t.Helper()
	for i := 0; i < 400; i++ {
		select {
		case ev := <-e.s.ch:
			e.n.handleScheduled(context.Background(), ev)
		default:
			return
		}
	}
	e.t.Fatal("the drain did not settle")
}

// tick runs one scheduler pass and then the drain until it settles.
func (e *schedEnv) tick() {
	e.t.Helper()
	e.s.tick(context.Background())
	e.drain()
}

// runTimers moves the clock to each pending timer in order, fires it and drains, until none is left.
func (e *schedEnv) runTimers() {
	e.t.Helper()
	for i := 0; i < 400; i++ {
		var next *schedTimer
		for _, tm := range e.timers {
			if !tm.stopped && !tm.fired && (next == nil || tm.at.Before(next.at)) {
				next = tm
			}
		}
		if next == nil {
			return
		}
		if d := next.at.Sub(e.clock.now()); d > 0 {
			e.clock.advance(d)
		}
		next.fired = true
		next.f()
		e.drain()
	}
	e.t.Fatal("timers did not settle")
}

func (e *schedEnv) pendingTimers() int {
	n := 0
	for _, tm := range e.timers {
		if !tm.stopped && !tm.fired {
			n++
		}
	}
	return n
}

func (e *schedEnv) summaries() []schedReq { return e.sp.requests("summary") }

// --- the daily digest's reads

// fsDigestOwner is one deliverable owner with a digest time; the scan row is derived from it and the
// fake's send rows when the scan runs (the SQL derives the latest slot, the in-flight flag and the
// slot arrays from slack_scheduled_sends the same way).
type fsDigestOwner struct {
	user     uuid.UUID
	digestAt pgtype.Time
	setAt    time.Time
	tz       string // the fenced zone
	quiet    bool   // quiet hours 22:00-08:00 (they never hold a digest)
	// staleTZ leaves the zone's last fetch attempt old, so the scan starts a background refresh.
	staleTZ bool
}

type fsFinished struct {
	user uuid.UUID
	row  store.ListSlackDigestFinishedRunsRow
}

type fsFire struct {
	user    uuid.UUID
	row     store.ListSlackDigestScheduleFiresRow
	firedAt time.Time
}

type fsWindow struct {
	call        string
	after, upto time.Time
}

// addDigestOwner registers an owner with a digest at hh:mm in zone tz, set at setAt (zero = never
// changed). The owner's context (what the drain reads) is set to match.
func (f *fakeSched) addDigestOwner(user uuid.UUID, hh, mm int, tz string, setAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digestOwners = append(f.digestOwners, fsDigestOwner{user: user, digestAt: clockTime(hh, mm), setAt: setAt, tz: tz})
	row := store.GetSlackNotifyContextRow{
		Outcome: "ping", Progress: "ping", Health: "ping", Automation: "ping",
		DigestAt: clockTime(hh, mm), DigestSetAt: tstzOrNull(setAt), FencedTz: tz,
		SlackResolvedID: pgtype.Text{String: "U1", Valid: true}, SlackLinkConfirmedAt: tstzOrNull(f.now().Add(-72 * time.Hour)),
		SlackTzFetchedAt: tstzOrNull(f.now()), SlackTzForID: pgtype.Text{String: "U1", Valid: true},
	}
	if f.ctxByUser == nil {
		f.ctxByUser = map[uuid.UUID]store.GetSlackNotifyContextRow{}
	}
	f.ctxByUser[user] = row
}

// staleZone makes the owner's last zone fetch attempt old, in the scan and in the drained read.
func (f *fakeSched) staleZone(user uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.digestOwners {
		if f.digestOwners[i].user == user {
			f.digestOwners[i].staleTZ = true
		}
	}
	row := f.ctxByUser[user]
	row.SlackTzFetchedAt = tstzOrNull(f.now().Add(-tzRefreshEvery - time.Hour))
	f.ctxByUser[user] = row
}

// addSend records a digest send row as an earlier attempt left it.
func (f *fakeSched) addSend(user uuid.UUID, kind, slot, state string, attempts int32) *fsSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fsSend{id: uuid.New(), user: user, kind: kind, slot: slot, state: state, attempts: attempts, claimedAt: f.now()}
	f.sends = append(f.sends, s)
	return s
}

func (f *fakeSched) sendsOf(user uuid.UUID, kind string) []*fsSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fsSend
	for _, s := range f.sends {
		if s.user == user && s.kind == kind {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakeSched) ListSlackDigestOwners(_ context.Context, a store.ListSlackDigestOwnersParams) ([]store.ListSlackDigestOwnersRow, error) {
	if err := f.enter("ListSlackDigestOwners"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digestPages = append(f.digestPages, a.After)
	owners := append([]fsDigestOwner(nil), f.digestOwners...)
	sort.Slice(owners, func(i, j int) bool { return owners[i].user.String() < owners[j].user.String() })
	utc := f.now().UTC()
	lo, hi := utc.AddDate(0, 0, -3).Format("2006-01-02"), utc.AddDate(0, 0, 1).Format("2006-01-02")
	var out []store.ListSlackDigestOwnersRow
	for _, o := range owners {
		if o.user.String() <= a.After.String() {
			continue
		}
		row := store.ListSlackDigestOwnersRow{
			UserID: o.user, DigestAt: o.digestAt, DigestSetAt: tstzOrNull(o.setAt), FencedTz: o.tz,
			SlackResolvedID: pgtype.Text{String: "U1", Valid: true}, SlackLinkConfirmedAt: tstzOrNull(f.now().Add(-72 * time.Hour)),
			Slots: []string{}, States: []string{}, Attempts: []int32{},
		}
		if o.quiet {
			row.QuietStart, row.QuietEnd = clockTime(22, 0), clockTime(8, 0)
		}
		// A stale zone is still fenced (fetched for the linked member) but its last fetch is old: the
		// production query returns a zone only while slack_tz_for_id matches the resolved id.
		row.SlackTzFetchedAt, row.SlackTzForID = tstzOrNull(f.now()), pgtype.Text{String: "U1", Valid: true}
		if o.staleTZ {
			row.SlackTzFetchedAt = tstzOrNull(f.now().Add(-tzRefreshEvery - time.Hour))
		}
		var mine []*fsSend
		for _, s := range f.sends {
			if s.user == o.user && s.kind == "digest" {
				mine = append(mine, s)
			}
		}
		sort.Slice(mine, func(i, j int) bool { return mine[i].slot < mine[j].slot })
		for _, s := range mine {
			if s.slot > row.LatestSlot {
				row.LatestSlot = s.slot
			}
			if s.state == "claimed" || s.state == "sending" {
				row.Inflight = true
			}
			if s.slot >= lo && s.slot <= hi {
				row.Slots, row.States, row.Attempts = append(row.Slots, s.slot), append(row.States, s.state), append(row.Attempts, s.attempts)
			}
		}
		out = append(out, row)
		if int32(len(out)) >= a.Page { //nolint:gosec // G115: tiny test counts
			break
		}
	}
	return out, nil
}

func (f *fakeSched) GetSlackScheduledSend(_ context.Context, a store.GetSlackScheduledSendParams) (store.SlackScheduledSend, error) {
	if err := f.enter("GetSlackScheduledSend"); err != nil {
		return store.SlackScheduledSend{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sends {
		if s.user == a.UserID && s.kind == a.Kind && s.slot == a.Slot {
			return store.SlackScheduledSend{
				ID: s.id, UserID: s.user, Kind: s.kind, Slot: s.slot, State: s.state, Attempts: s.attempts,
				OwnerInstance: s.owner, ClaimedAt: tstzOrNull(s.claimedAt),
			}, nil
		}
	}
	return store.SlackScheduledSend{}, pgx.ErrNoRows
}

func (f *fakeSched) GetSlackDigestCutoff(_ context.Context, user uuid.UUID) (pgtype.Timestamptz, error) {
	if err := f.enter("GetSlackDigestCutoff"); err != nil {
		return pgtype.Timestamptz{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var best *fsSend
	for _, s := range f.sends {
		if s.user == user && s.kind == "digest" && s.state == "posted" && (best == nil || s.claimedAt.After(best.claimedAt)) {
			best = s
		}
	}
	if best == nil {
		return pgtype.Timestamptz{}, pgx.ErrNoRows
	}
	return tstzOrNull(best.claimedAt), nil
}

// finishedIn is the owner's finished runs in (after, upto], newest first.
func (f *fakeSched) finishedIn(user uuid.UUID, after, upto time.Time) []store.ListSlackDigestFinishedRunsRow {
	var out []store.ListSlackDigestFinishedRunsRow
	for _, r := range f.finished {
		if e := r.row.EndedAt.Time; r.user == user && e.After(after) && !e.After(upto) {
			out = append(out, r.row)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].EndedAt.Time.After(out[j].EndedAt.Time) })
	return out
}

func (f *fakeSched) ListSlackDigestFinishedRuns(_ context.Context, a store.ListSlackDigestFinishedRunsParams) ([]store.ListSlackDigestFinishedRunsRow, error) {
	if err := f.enter("ListSlackDigestFinishedRuns"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.windows = append(f.windows, fsWindow{"finished", a.After.Time, a.Upto.Time})
	rows := f.finishedIn(a.UserID, a.After.Time, a.Upto.Time)
	return rows[:min(len(rows), 11)], nil
}

func (f *fakeSched) CountSlackDigestFinishedRuns(_ context.Context, a store.CountSlackDigestFinishedRunsParams) (int32, error) {
	if err := f.enter("CountSlackDigestFinishedRuns"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return int32(min(len(f.finishedIn(a.UserID, a.After.Time, a.Upto.Time)), 1000)), nil
}

func (f *fakeSched) ListSlackDigestScheduleFires(_ context.Context, a store.ListSlackDigestScheduleFiresParams) ([]store.ListSlackDigestScheduleFiresRow, error) {
	if err := f.enter("ListSlackDigestScheduleFires"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.windows = append(f.windows, fsWindow{"fires", a.After.Time, a.Upto.Time})
	var out []store.ListSlackDigestScheduleFiresRow
	for _, r := range f.fires {
		if r.user == a.UserID && r.firedAt.After(a.After.Time) && !r.firedAt.After(a.Upto.Time) {
			out = append(out, r.row)
		}
	}
	return out, nil
}
