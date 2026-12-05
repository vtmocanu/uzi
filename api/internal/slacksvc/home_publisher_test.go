package slacksvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The App Home publisher tests (PRD #4848, plan section 5, tests T1 to T19).
//
// Everything runs against three fakes and a fake clock, and is driven by calling the publisher's
// loop (drain, nextWake) directly, so no test sleeps and every timestamp is exact:
//
//   - hpStore implements the documented SQL semantics of the ledger queries (the fence predicate,
//     the seq increment, the ambiguous_until fold, MarkSlackHomeViewCleared's retirement rule, the
//     claim's ordering and checked_at advance) on a database clock that can be offset from the api
//     clock. It models the SQL; the SQL itself is proven by the store's LiveDB tests, so a mutation
//     of the SQL is not caught here, a mutation of how the publisher uses it is.
//   - hpSlack is a fake Slack workspace behind homeAPI. It keeps what each Slack user's Home shows
//     (with a hash), applies views.publish with Slack's compare-and-set on that hash, and can lose,
//     delay, rate limit or ambiguously acknowledge a request. It calls the production nonce
//     stamping and the production error classification, and spends the shared budget exactly as the
//     production poster does. Two hash models: a fresh hash per applied request, and a content hash
//     (views that differ only by the nonce hash differently).
//   - hpSource serves each owner's Home data.
//
// Tests are named for the plan test they implement. The change-triggered variants (T12's stale
// change refresh, T14's change job, the viewer index) are in home_changes_test.go, and the
// permalinks in home_permalinks_test.go, on the same fakes.
//
//	T1  TestHomeLateArrival_ClearBeforeALateRequest, _NonceKeepsContentHashesApart
//	T1c TestHomeLateArrival_AmbiguousRequestIsCarriedIntoLaterRequests
//	T1d TestHomeLateArrival_RevocationOverwritesAnAmbiguousRequestThatLanded
//	T2  TestHomeRestart_StartupPassClearsARevokedHome
//	T3  TestHomeCrash_AfterSlackAcceptsTheStartupPassClears
//	T4  TestHomeAmbiguousPublish_KeepsTheRowPendingAndTheNextRenderPublishes
//	T5  TestHomeFence_RevocationBeforeTheFenceSendsNothing
//	T6  TestHomeFence_RevocationAfterTheFenceSendsOnceThenTheClearIsNext
//	T7  TestHomeOpen_ColdOpen..., TestHomeBootstrap_*, TestHomeClear_HashlessAck...
//	T8  TestHomeRateLimit_*, TestHomeBudgetDenial_HookClearIsNotAnAttempt
//	T9  TestHomeSpacing_*
//	T10 TestHomeBudget_ExhaustedMakesNoCallUntilTheWake
//	T11 TestHomeOpen_ColdOpen..., TestHomeConflict_NaturalHashConflictRerunsFromTheClearedCache
//	T12 TestHomeStaleClears_NeverWipeALegitimateView
//	T13 TestHomeHandoff_*, TestHomeHash_EventHashOlderThanOurLatestAckIsDiscarded
//	T14 TestHomeInstallBinding_*
//	T15 TestHomeFingerprint_*
//	T16 TestHomeClearPriority_RowClearsBeforeTheNextOpen
//	T17 TestHomeRecheck_*
//	T18 TestHomeOwnerKey_ClearsTheOwnersRowWhenTheHookNamedAStaleId
//	T19 TestHomeGate_*, TestHomeSend_*
//	also: TestHomeTokenSwitch_*, TestHomeSweep_*, TestHomeFence_ErrorSendsNothing..., TestHomePanic_*
//	also: TestHomeNoBotToken_*, TestHomeInstallUnavailable_*, TestHomePoster_*, and the mutation-proof
//	regressions at the end of the file

const hpInstall = "E1|T1|A1" // what routeHomeOpened builds from the shared grid and "A1"

var (
	hpA = homeUUID(101)
	hpB = homeUUID(102)
	hpC = homeUUID(103)
)

var errHPDB = errors.New("hp: database unavailable")

// ---- clock ---------------------------------------------------------------------------------

type hpClock struct {
	mu   sync.Mutex
	t    time.Time
	tick time.Duration // added after every Now: T19's clock that moves on every read
}

func newHPClock() *hpClock { return &hpClock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)} }

func (c *hpClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.t
	c.t = c.t.Add(c.tick)
	return t
}

// at is the current time without moving it.
func (c *hpClock) at() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *hpClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *hpClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// ---- the ledger ----------------------------------------------------------------------------

type hpLink struct {
	user uuid.UUID
	gen  string
}

// hpRow is one slack_home_views row. Times are on the database clock.
type hpRow struct {
	install, slack string
	userID         uuid.UUID
	gen            string
	hasRunData     bool
	pending        bool
	ambiguousUntil *time.Time
	lastClearAt    *time.Time
	checkedAt      *time.Time
	seq            int64
	publishedAt    time.Time
	latestSendAt   time.Time
	attempts       int32
}

func hpKey(install, slackID string) string { return install + "#" + slackID }

type hpStore struct {
	mu     sync.Mutex
	clock  *hpClock
	offset time.Duration // database clock minus api clock
	links  map[string]hpLink
	rows   map[string]*hpRow
	calls  map[string]int
	times  map[string][]time.Time
	errs   map[string]error // a persistent error per method
	failN  map[string]int   // fail the next n calls of a method
	// forceMismatch makes the claim report a mismatch for an id whatever the link says: the hint of
	// a snapshot older than a relink.
	forceMismatch map[string]bool
	fenceNoRows   bool
	fenceSeqs     []int64
	// runs and anchors are what GetRunOwnerForSlackHome and ListSlackHomeAnchors read (home_changes_test.go).
	runs        map[uuid.UUID]hpRunInfo
	anchors     map[uuid.UUID]hpAnchor
	anchorQuery [][]uuid.UUID // the run ids of every ListSlackHomeAnchors call

	// Hooks run outside the lock, at the named point of the call.
	onGetView   func(slackID string)
	afterUpsert func(slackID string)
	onResolve   func(slackID string)
	onListOwner func(owner uuid.UUID)
}

func newHPStore(c *hpClock) *hpStore {
	return &hpStore{
		clock: c, links: map[string]hpLink{}, rows: map[string]*hpRow{}, calls: map[string]int{},
		times: map[string][]time.Time{}, errs: map[string]error{}, failN: map[string]int{},
		forceMismatch: map[string]bool{}, runs: map[uuid.UUID]hpRunInfo{}, anchors: map[uuid.UUID]hpAnchor{},
	}
}

var _ HomeStore = (*hpStore)(nil)

func (s *hpStore) dbNow() time.Time { return s.clock.Now().Add(s.offset) }

func tstz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func tstzp(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return tstz(*t)
}

// enter counts and timestamps a call and applies the injected failures.
func (s *hpStore) enter(ctx context.Context, method string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[method]++
	s.times[method] = append(s.times[method], s.clock.at())
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.failN[method] > 0 {
		s.failN[method]--
		return errHPDB
	}
	return s.errs[method]
}

func (s *hpStore) link(slackID string, user uuid.UUID, gen string) {
	s.mu.Lock()
	s.links[slackID] = hpLink{user: user, gen: gen}
	s.mu.Unlock()
}

func (s *hpStore) unlink(slackID string) {
	s.mu.Lock()
	delete(s.links, slackID)
	s.mu.Unlock()
}

func (s *hpStore) count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

func (s *hpStore) callTimes(method string) []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.times[method]...)
}

func (s *hpStore) row(install, slackID string) (hpRow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[hpKey(install, slackID)]
	if !ok {
		return hpRow{}, false
	}
	return *r, true
}

func (s *hpStore) seed(r hpRow) {
	s.mu.Lock()
	cp := r
	s.rows[hpKey(r.install, r.slack)] = &cp
	s.mu.Unlock()
}

func (s *hpStore) allRows() []hpRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []hpRow
	for _, r := range s.rows {
		out = append(out, *r)
	}
	return out
}

func (s *hpStore) ResolveSlackHomeLink(ctx context.Context, slackID string) (store.ResolveSlackHomeLinkRow, error) {
	if err := s.enter(ctx, "ResolveSlackHomeLink"); err != nil {
		return store.ResolveSlackHomeLinkRow{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[slackID]
	if !ok {
		return store.ResolveSlackHomeLinkRow{}, pgx.ErrNoRows
	}
	return store.ResolveSlackHomeLinkRow{UserID: l.user, LinkGeneration: l.gen}, nil
}

func (s *hpStore) GetSlackHomeView(ctx context.Context, arg store.GetSlackHomeViewParams) (store.GetSlackHomeViewRow, error) {
	if hook := s.onGetView; hook != nil {
		hook(arg.SlackUserID)
	}
	if err := s.enter(ctx, "GetSlackHomeView"); err != nil {
		return store.GetSlackHomeViewRow{}, err
	}
	now := s.dbNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[hpKey(arg.InstallKey, arg.SlackUserID)]
	if !ok {
		return store.GetSlackHomeViewRow{}, pgx.ErrNoRows
	}
	return store.GetSlackHomeViewRow{
		InstallKey: r.install, SlackUserID: r.slack, UserID: r.userID, LinkGeneration: r.gen,
		HasRunData: r.hasRunData, PendingPublish: r.pending, AmbiguousUntil: tstzp(r.ambiguousUntil),
		PublishSeq: r.seq, PublishedAt: tstz(r.publishedAt), LatestSendAt: tstz(r.latestSendAt),
		LastClearAt: tstzp(r.lastClearAt), CheckedAt: tstzp(r.checkedAt), ClearAttempts: r.attempts,
		ReadAt: tstz(now), WindowRemaining: max(r.latestSendAt.Sub(now).Seconds(), 0),
	}, nil
}

// UpsertSlackHomeViewPopulated is the fence: one atomic step that re-reads the confirmed active
// link and writes the ledger row, exactly as the SQL does. SET expressions of the conflict branch
// read the OLD row (the ambiguous_until fold uses the previous pending flag and send window).
func (s *hpStore) UpsertSlackHomeViewPopulated(ctx context.Context, arg store.UpsertSlackHomeViewPopulatedParams) (int64, error) {
	if err := s.enter(ctx, "UpsertSlackHomeViewPopulated"); err != nil {
		return 0, err
	}
	now := s.dbNow()
	s.mu.Lock()
	if s.fenceNoRows {
		s.mu.Unlock()
		return 0, pgx.ErrNoRows
	}
	l, ok := s.links[arg.SlackUserID]
	if !ok || l.user != arg.UserID || l.gen != arg.LinkGeneration {
		s.mu.Unlock()
		return 0, pgx.ErrNoRows
	}
	window := time.Duration(arg.SendWindowSeconds * float64(time.Second))
	k := hpKey(arg.InstallKey, arg.SlackUserID)
	r, exists := s.rows[k]
	var seq int64
	if !exists {
		s.rows[k] = &hpRow{install: arg.InstallKey, slack: arg.SlackUserID, userID: arg.UserID, gen: arg.LinkGeneration,
			hasRunData: true, pending: true, seq: 1, publishedAt: now, latestSendAt: now.Add(window)}
		seq = 1
	} else {
		takeover := r.lastClearAt != nil && !r.lastClearAt.Before(r.latestSendAt)
		if r.hasRunData && (r.userID != arg.UserID || r.gen != arg.LinkGeneration) && !takeover {
			s.mu.Unlock()
			return 0, pgx.ErrNoRows
		}
		amb := r.ambiguousUntil
		if r.pending {
			hold := r.latestSendAt.Add(24 * time.Hour)
			if r.ambiguousUntil != nil && r.ambiguousUntil.After(hold) {
				hold = *r.ambiguousUntil
			}
			amb = &hold
		}
		r.userID, r.gen, r.hasRunData, r.ambiguousUntil, r.pending = arg.UserID, arg.LinkGeneration, true, amb, true
		r.publishedAt, r.latestSendAt, r.attempts, r.lastClearAt = now, now.Add(window), 0, nil
		r.seq++
		seq = r.seq
	}
	s.fenceSeqs = append(s.fenceSeqs, seq)
	s.mu.Unlock()
	if hook := s.afterUpsert; hook != nil {
		hook(arg.SlackUserID)
	}
	return seq, nil
}

func (s *hpStore) ResolveSlackHomePublish(ctx context.Context, arg store.ResolveSlackHomePublishParams) (int64, error) {
	if err := s.enter(ctx, "ResolveSlackHomePublish"); err != nil {
		return 0, err
	}
	s.mu.Lock()
	r, ok := s.rows[hpKey(arg.InstallKey, arg.SlackUserID)]
	var n int64
	if ok && r.seq == arg.PublishSeq {
		r.pending, n = false, 1
	}
	s.mu.Unlock()
	if hook := s.onResolve; hook != nil {
		hook(arg.SlackUserID)
	}
	return n, nil
}

// MarkSlackHomeViewCleared retires the row only when no populated request can still land: the
// latest one is settled or older than 24 hours, AND every earlier ambiguous hold has passed.
func (s *hpStore) MarkSlackHomeViewCleared(ctx context.Context, arg store.MarkSlackHomeViewClearedParams) (bool, error) {
	if err := s.enter(ctx, "MarkSlackHomeViewCleared"); err != nil {
		return false, err
	}
	now := s.dbNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[hpKey(arg.InstallKey, arg.SlackUserID)]
	if !ok || !r.hasRunData || r.seq != arg.PublishSeq {
		return false, pgx.ErrNoRows
	}
	at := arg.ClearReadAt.Time
	r.lastClearAt, r.attempts = &at, 0
	settled := !r.pending || r.latestSendAt.Before(now.Add(-24*time.Hour))
	held := r.ambiguousUntil != nil && r.ambiguousUntil.After(now)
	r.hasRunData = !settled || held
	return r.hasRunData, nil
}

func (s *hpStore) RecordSlackHomeClearFailed(ctx context.Context, arg store.RecordSlackHomeClearFailedParams) error {
	if err := s.enter(ctx, "RecordSlackHomeClearFailed"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.rows[hpKey(arg.InstallKey, arg.SlackUserID)]; ok && r.hasRunData {
		r.attempts++
	}
	return nil
}

func (s *hpStore) ListSlackHomeViewsForOwner(ctx context.Context, arg store.ListSlackHomeViewsForOwnerParams) ([]store.SlackHomeView, error) {
	if hook := s.onListOwner; hook != nil {
		hook(arg.UserID)
	}
	if err := s.enter(ctx, "ListSlackHomeViewsForOwner"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rs []*hpRow
	for _, r := range s.rows {
		if r.install == arg.InstallKey && r.userID == arg.UserID && r.hasRunData {
			rs = append(rs, r)
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].slack < rs[j].slack })
	if len(rs) > homeOwnerListCap {
		rs = rs[:homeOwnerListCap]
	}
	out := []store.SlackHomeView{}
	for _, r := range rs {
		out = append(out, store.SlackHomeView{
			InstallKey: r.install, SlackUserID: r.slack, UserID: r.userID, LinkGeneration: r.gen,
			HasRunData: r.hasRunData, PendingPublish: r.pending, AmbiguousUntil: tstzp(r.ambiguousUntil),
			PublishSeq: r.seq, PublishedAt: tstz(r.publishedAt), LatestSendAt: tstz(r.latestSendAt),
			LastClearAt: tstzp(r.lastClearAt), CheckedAt: tstzp(r.checkedAt), ClearAttempts: r.attempts,
		})
	}
	return out, nil
}

// ClaimSlackHomeRecheck is one pass's work set: the install's populated rows, never-checked first,
// then oldest checked_at, Slack id breaking ties, up to MaxRows; every claimed row's checked_at
// advances to the statement time. A row another session holds would be waited for, never skipped,
// so every row is returned.
func (s *hpStore) ClaimSlackHomeRecheck(ctx context.Context, arg store.ClaimSlackHomeRecheckParams) ([]store.ClaimSlackHomeRecheckRow, error) {
	if err := s.enter(ctx, "ClaimSlackHomeRecheck"); err != nil {
		return nil, err
	}
	now := s.dbNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	var rs []*hpRow
	for _, r := range s.rows {
		if r.install == arg.InstallKey && r.hasRunData {
			rs = append(rs, r)
		}
	}
	sort.Slice(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		switch {
		case a.checkedAt == nil && b.checkedAt != nil:
			return true
		case a.checkedAt != nil && b.checkedAt == nil:
			return false
		case a.checkedAt != nil && !a.checkedAt.Equal(*b.checkedAt):
			return a.checkedAt.Before(*b.checkedAt)
		}
		return a.slack < b.slack
	})
	if int(arg.MaxRows) < len(rs) {
		rs = rs[:arg.MaxRows]
	}
	out := []store.ClaimSlackHomeRecheckRow{}
	for _, r := range rs {
		l, ok := s.links[r.slack]
		mismatch := !ok || l.user != r.userID || l.gen != r.gen || s.forceMismatch[r.slack]
		out = append(out, store.ClaimSlackHomeRecheckRow{
			SlackUserID: r.slack, UserID: r.userID, LinkGeneration: r.gen, PublishSeq: r.seq,
			PrevCheckedAt: tstzp(r.checkedAt), ClaimedAt: tstz(now), Mismatch: mismatch,
		})
		at := now
		r.checkedAt = &at
	}
	return out, nil
}

// ---- Slack ---------------------------------------------------------------------------------

type hpAct int

const (
	actApply      hpAct = iota // apply (with Slack's compare-and-set) and acknowledge
	actConflict                // answer hash_conflict, not applied
	actRateLimit               // answer 429, not applied
	actErrLost                 // an error, not applied (lost in flight)
	actErrApplied              // an error, applied (the reply was lost)
	actErrLate                 // an error, not applied yet: it arrives later (applyLate)
	actDeny                    // the budget refuses: no call is made
	actNoHash                  // applied and acknowledged, but the reply carries no hash
)

// hpCall is one views.publish that reached Slack.
type hpCall struct {
	n          int
	ord        int // position among every Slack call, views.publish and chat.getPermalink alike
	at         time.Time
	install    string
	slack      string
	populated  bool
	reqHash    string
	prio       Priority
	kind       string // blank, link or view: what the blocks were
	fp         string
	deadlineIn time.Duration
	outcome    string
	newHash    string
}

type hpRule struct {
	match func(hpCall) bool
	act   hpAct
	retry time.Duration
	left  int // calls it still applies to; negative = unlimited
}

type hpView struct{ kind, fp, content, hash string }

type hpLate struct {
	key  string
	req  *string // nil: a hashless request
	view hpView
}

// hpSlack is the fake workspace. It implements homeAPI.
type hpSlack struct {
	mu          sync.Mutex
	clock       *hpClock
	budget      *SlackBudget
	contentHash bool
	key         string
	instErr     error
	clients     map[*homeClient]string
	views       map[string]*hpView
	log         []hpCall
	denied      int
	zeroHash    int
	rules       []*hpRule
	late        []hpLate
	seq         int
	blankFP     string
	linkFP      string
	onCall      func(hpCall) // before the request is applied
	afterCall   func(hpCall) // after it was applied (or not), before the reply

	// The chat.getPermalink side (home_permalinks_test.go).
	ord         int
	permaDenied int // chat.getPermalink calls the budget refused
	perma       []hpPermalinkCall
	permaRules  []*hpPermaRule
	permalink   func(channel, ts string) string
	onPermalink func(hpPermalinkCall) // before the reply
}

var _ homeAPI = (*hpSlack)(nil)

func newHPSlack(c *hpClock, b *SlackBudget) *hpSlack {
	return &hpSlack{
		clock: c, budget: b, key: hpInstall, clients: map[*homeClient]string{}, views: map[string]*hpView{},
		blankFP: homeFingerprint(homeBlankBlocks(homeBase)), linkFP: homeFingerprint(homeLinkBlocks(homeBase)),
	}
}

func (s *hpSlack) InstallClient(context.Context) (*homeClient, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.instErr != nil {
		return nil, "", s.instErr
	}
	c := &homeClient{}
	s.clients[c] = s.key
	return c, s.key, nil
}

func (s *hpSlack) PublishHomeEmpty(ctx context.Context, c *homeClient, slackID string, blocks []slack.Block) (string, error) {
	return s.publish(ctx, c, slackID, blocks, nil)
}

func (s *hpSlack) PublishHomePopulated(ctx context.Context, c *homeClient, slackID string, blocks []slack.Block, hash string) (string, error) {
	if hash == "" {
		s.mu.Lock()
		s.zeroHash++
		s.mu.Unlock()
		return "", ErrHomeNoRequestHash
	}
	return s.publish(ctx, c, slackID, blocks, &hash)
}

func (s *hpSlack) kindOfLocked(fp string) string {
	switch fp {
	case s.blankFP:
		return "blank"
	case s.linkFP:
		return "link"
	}
	return "view"
}

func (s *hpSlack) viewLocked(key string) *hpView {
	v, ok := s.views[key]
	if !ok {
		v = &hpView{kind: "default", hash: "h0"}
		s.views[key] = v
	}
	return v
}

// applyLocked is Slack's compare-and-set: a request with a hash applies only when it equals the
// hash of the view currently shown.
func (s *hpSlack) applyLocked(key string, req *string, v hpView) (string, bool) {
	if req != nil && *req != s.viewLocked(key).hash {
		return "", false
	}
	s.seq++
	if s.contentHash {
		sum := sha256.Sum256([]byte(v.content))
		v.hash = "hc" + hex.EncodeToString(sum[:6])
	} else {
		v.hash = fmt.Sprintf("hf%d", s.seq)
	}
	s.views[key] = &v
	return v.hash, true
}

func (s *hpSlack) matchLocked(c hpCall) *hpRule {
	for _, r := range s.rules {
		if r.left != 0 && r.match(c) {
			if r.left > 0 {
				r.left--
			}
			return r
		}
	}
	return nil
}

func (s *hpSlack) publish(ctx context.Context, c *homeClient, slackID string, blocks []slack.Block, hash *string) (string, error) {
	nonce, err := newHomeNonce()
	if err != nil {
		return "", err
	}
	stamped, err := stampHomeNonce(blocks, nonce)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(stamped)
	if err != nil {
		return "", err
	}
	prio := slackPriority(ctx)
	fp := homeFingerprint(blocks)

	s.mu.Lock()
	s.ord++
	call := hpCall{n: len(s.log) + 1, ord: s.ord, at: s.clock.at(), install: s.clients[c], slack: slackID, populated: hash != nil,
		prio: prio, kind: s.kindOfLocked(fp), fp: fp}
	if hash != nil {
		call.reqHash = *hash
	}
	if dl, ok := ctx.Deadline(); ok {
		call.deadlineIn = time.Until(dl)
	}
	rule := s.matchLocked(call)
	act := actApply
	if rule != nil {
		act = rule.act
	}
	if act == actDeny {
		s.denied++
		s.mu.Unlock()
		return "", ErrSlackBudgetDenied
	}
	s.mu.Unlock()
	// The production poster spends the budget immediately before the HTTP call.
	if !s.budget.Admit(MethodViewsPublish, prio) {
		s.mu.Lock()
		s.denied++
		s.mu.Unlock()
		return "", ErrSlackBudgetDenied
	}

	s.mu.Lock()
	call.n = len(s.log) + 1
	key := hpKey(call.install, slackID)
	// What the view is: the stamped blocks (the nonce is the first block's id). A mutation that stops
	// stamping makes two views of the same content identical, and so hash alike.
	view := hpView{kind: call.kind, fp: fp, content: string(raw)}
	onCall := s.onCall
	s.mu.Unlock()
	if onCall != nil {
		onCall(call)
	}

	s.mu.Lock()
	var raw429 error
	var newHash string
	applied := false
	switch act {
	case actConflict:
		call.outcome, raw429 = "conflict", slack.SlackErrorResponse{Err: "hash_conflict"}
	case actRateLimit:
		retry := 30 * time.Second
		if rule != nil && rule.retry > 0 {
			retry = rule.retry
		}
		call.outcome, raw429 = "429", &slack.RateLimitedError{RetryAfter: retry}
	case actErrLost:
		call.outcome, raw429 = "error-lost", errors.New("context deadline exceeded")
	case actErrLate:
		call.outcome, raw429 = "error-late", errors.New("context deadline exceeded")
		var req *string // nil: a hashless request, which Slack applies unconditionally
		if hash != nil {
			h := *hash
			req = &h
		}
		s.late = append(s.late, hpLate{key: key, req: req, view: view})
	default: // apply, apply and fail, apply and drop the hash
		newHash, applied = s.applyLocked(key, hash, view)
		switch {
		case !applied:
			call.outcome, raw429 = "conflict", slack.SlackErrorResponse{Err: "hash_conflict"}
		case act == actErrApplied:
			call.outcome, raw429 = "error-applied", errors.New("context deadline exceeded")
		case act == actNoHash:
			call.outcome, call.newHash, newHash = "applied-nohash", newHash, ""
		default:
			call.outcome, call.newHash = "applied", newHash
		}
	}
	s.log = append(s.log, call)
	afterCall := s.afterCall
	s.mu.Unlock()

	s.budget.Observe(MethodViewsPublish, raw429)
	if afterCall != nil {
		afterCall(call)
	}
	if raw429 != nil {
		return "", classifyHomePublish(raw429)
	}
	return newHash, nil
}

// ---- Slack: scripting and reading ----

func isPopulated(c hpCall) bool { return c.populated }
func isEmpty(c hpCall) bool     { return !c.populated }

func (s *hpSlack) rule(match func(hpCall) bool, act hpAct, times int, retry time.Duration) {
	s.mu.Lock()
	s.rules = append(s.rules, &hpRule{match: match, act: act, left: times, retry: retry})
	s.mu.Unlock()
}

func (s *hpSlack) once(match func(hpCall) bool, act hpAct) { s.rule(match, act, 1, 0) }

func (s *hpSlack) calls() []hpCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]hpCall(nil), s.log...)
}

func (s *hpSlack) callsWhere(f func(hpCall) bool) []hpCall {
	var out []hpCall
	for _, c := range s.calls() {
		if f(c) {
			out = append(out, c)
		}
	}
	return out
}

func (s *hpSlack) populated(slackID string) []hpCall {
	return s.callsWhere(func(c hpCall) bool { return c.populated && c.slack == slackID })
}

func (s *hpSlack) empties(slackID string) []hpCall {
	return s.callsWhere(func(c hpCall) bool { return !c.populated && c.slack == slackID })
}

// hash is the hash of the view Slack currently shows slackID under the current installation: what
// an app_home_opened event would carry.
func (s *hpSlack) hash(slackID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(hpKey(s.key, slackID)).hash
}

func (s *hpSlack) kind(install, slackID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(hpKey(install, slackID)).kind
}

func (s *hpSlack) viewFP(install, slackID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(hpKey(install, slackID)).fp
}

func (s *hpSlack) setKey(key string) {
	s.mu.Lock()
	s.key = key
	s.mu.Unlock()
}

// setView puts a view on slackID's Home directly: seeded state, or something other than uzi
// changing what Slack shows.
func (s *hpSlack) setView(install, slackID, kind string) {
	s.mu.Lock()
	s.seq++
	s.views[hpKey(install, slackID)] = &hpView{kind: kind, hash: fmt.Sprintf("hx%d", s.seq)}
	s.mu.Unlock()
}

// applyLate delivers the i-th delayed request now. It reports whether Slack applied it.
func (s *hpSlack) applyLate(i int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.late[i]
	_, ok := s.applyLocked(l.key, l.req, l.view)
	return ok
}

func (s *hpSlack) shown() map[string]hpView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]hpView{}
	for k, v := range s.views {
		out[k] = *v
	}
	return out
}

// ---- Home data -----------------------------------------------------------------------------

type hpSource struct {
	mu       sync.Mutex
	data     map[uuid.UUID]HomeData
	reads    map[uuid.UUID]int
	total    int
	err      error
	onRead   func(owner uuid.UUID)
	panicFor map[uuid.UUID]bool
}

var _ HomeSource = (*hpSource)(nil)

func newHPSource() *hpSource {
	return &hpSource{data: map[uuid.UUID]HomeData{}, reads: map[uuid.UUID]int{}, panicFor: map[uuid.UUID]bool{}}
}

func (s *hpSource) Home(_ context.Context, owner uuid.UUID) (HomeData, error) {
	s.mu.Lock()
	s.reads[owner]++
	s.total++
	d, hook, err, boom := s.data[owner], s.onRead, s.err, s.panicFor[owner]
	s.mu.Unlock()
	if boom {
		panic("hp: the Home source exploded")
	}
	if hook != nil {
		hook(owner)
	}
	if err != nil {
		return HomeData{}, err
	}
	return d, nil
}

func (s *hpSource) set(owner uuid.UUID, d HomeData) {
	s.mu.Lock()
	s.data[owner] = d
	s.mu.Unlock()
}

func (s *hpSource) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func (s *hpSource) readsOf(owner uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[owner]
}

// hpData is a Home whose render differs for every n: one running run, numbered n.
func hpData(n int) HomeData {
	return HomeData{Runs: []apitypes.RunListItemDTO{homeLive(n, 40)}, Usage: homeUsage(), ReadAt: homeRead}
}

// hpFP is the fingerprint of the view a Home renders to.
func hpFP(d HomeData) string { return homeFingerprint(homeBlocks(d, homeBase, nil)) }

// ---- the environment -----------------------------------------------------------------------

type hpLogBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *hpLogBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Len() > 4<<20 { // a spinning publisher must not exhaust memory through its log
		return len(p), nil
	}
	return l.b.Write(p)
}

func (l *hpLogBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type hpOpts struct {
	contentHash bool
	noBudget    bool
	noStartup   bool
	verifier    bool
	timeout     time.Duration
}

func withContentHash() func(*hpOpts) { return func(o *hpOpts) { o.contentHash = true } }
func withoutBudget() func(*hpOpts)   { return func(o *hpOpts) { o.noBudget = true } }
func withoutStartup() func(*hpOpts)  { return func(o *hpOpts) { o.noStartup = true } }

// withVerifier gives the publisher a delivery verifier (home_permalinks_test.go): U1, U2 and U3's
// owners are each a verified match for their own DM (D1, D2, D3). Without it the publisher renders
// web links only.
func withVerifier() func(*hpOpts) { return func(o *hpOpts) { o.verifier = true } }
func withTimeout(d time.Duration) func(*hpOpts) {
	return func(o *hpOpts) { o.timeout = d }
}

type hpEnv struct {
	t      *testing.T
	clock  *hpClock
	budget *SlackBudget
	store  *hpStore
	slack  *hpSlack
	src    *hpSource
	pub    *HomePublisher
	logs   *hpLogBuf
	ctx    context.Context
	cancel context.CancelFunc
	// verifier is the fake delivery verifier (withVerifier), nil without it.
	verifier *hpVerifier

	mu     sync.Mutex
	resets int
	cfg    HomePublisherConfig
}

// newHPEnv builds the fakes and a publisher over them, with U1, U2 and U3 linked to A, B and C and
// each owner's Home a different render, and runs the startup pass so a test begins with the
// publisher idle (withoutStartup leaves the pass to the test).
func newHPEnv(t *testing.T, opts ...func(*hpOpts)) *hpEnv {
	t.Helper()
	var o hpOpts
	for _, f := range opts {
		f(&o)
	}
	clock := newHPClock()
	var budget *SlackBudget
	if !o.noBudget {
		budget = newSlackBudget(clock.Now)
	}
	e := &hpEnv{t: t, clock: clock, budget: budget, store: newHPStore(clock), src: newHPSource(), logs: &hpLogBuf{}}
	e.slack = newHPSlack(clock, budget)
	e.slack.contentHash = o.contentHash
	e.ctx, e.cancel = context.WithCancel(context.Background())
	t.Cleanup(e.cancel)
	e.store.link("U1", hpA, "gA")
	e.store.link("U2", hpB, "gB")
	e.store.link("U3", hpC, "gC")
	e.src.set(hpA, hpData(1))
	e.src.set(hpB, hpData(2))
	e.src.set(hpC, hpData(3))
	// Commit ordering, on every populated call of every test: the committed ledger row for this
	// (installation, Slack id) exists and says run data may be displayed, with the request pending.
	e.slack.onCall = func(c hpCall) {
		if !c.populated {
			return
		}
		r, ok := e.store.row(c.install, c.slack)
		if !ok || !r.hasRunData || !r.pending {
			t.Errorf("a populated views.publish was sent without a committed pending ledger row: %+v ok=%v", r, ok)
		}
	}
	e.cfg = HomePublisherConfig{
		Store: e.store, Source: e.src, Budget: budget, BaseURL: func(context.Context) (string, error) { return homeBase, nil },
		HTTPTimeout: o.timeout, Logger: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now: clock.Now, ResetDelivery: func() { e.mu.Lock(); e.resets++; e.mu.Unlock() },
	}
	if o.verifier {
		e.verifier = newHPVerifier()
		e.verifier.set(hpA, "D1", "U1", VerdictMatch)
		e.verifier.set(hpB, "D2", "U2", VerdictMatch)
		e.verifier.set(hpC, "D3", "U3", VerdictMatch)
		e.cfg.Verifier = e.verifier
	}
	e.restart()
	t.Cleanup(e.assertInvariant)
	if !o.noStartup {
		e.drain()
	}
	return e
}

// restart replaces the publisher with a fresh one over the same store, Slack and clock: a process
// restart. A cancelled context (a crash) is replaced too.
func (e *hpEnv) restart() {
	e.t.Helper()
	if e.ctx.Err() != nil {
		e.ctx, e.cancel = context.WithCancel(context.Background())
		e.t.Cleanup(e.cancel)
	}
	p, err := newHomePublisher(e.cfg, e.slack)
	if err != nil {
		e.t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = p
}

func (e *hpEnv) resetCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.resets
}

// drain runs every job that is ready. A publisher that keeps finding ready work forever (a retry
// with no backoff) fails the test instead of hanging it.
func (e *hpEnv) drain() {
	e.t.Helper()
	for i := 0; e.ctx.Err() == nil && e.pub.step(e.ctx); i++ {
		if i >= 100000 {
			e.t.Fatalf("the publisher is spinning: %d jobs ran in one drain", i)
		}
	}
}

func (e *hpEnv) open(slackID, hash string) {
	e.pub.OpenedBy(slackID, hash, e.slack.key, e.clock.at())
}

// run drives the publisher for d of fake time the way Run does: drain what is ready, jump to the
// next wake, repeat. It fails the test if the publisher keeps asking to run without making
// progress (a spin).
func (e *hpEnv) run(d time.Duration) {
	e.t.Helper()
	e.runWakes(d)
}

// runWakes is run, and returns how many times the publisher woke (the timer fired, or an input was
// already due) inside d.
func (e *hpEnv) runWakes(d time.Duration) int {
	e.t.Helper()
	end := e.clock.at().Add(d)
	wakes := 0
	for i := 0; ; i++ {
		if i > 200000 {
			e.t.Fatalf("the publisher is spinning: still has work after %d wakes", i)
		}
		e.drain()
		wake, ok := e.pub.nextWake()
		if !ok || wake.After(end) {
			break
		}
		wakes++
		if wake.After(e.clock.at()) {
			e.clock.Set(wake)
		}
	}
	e.clock.Set(end)
	e.drain()
	return wakes
}

// advance moves the clock and drains what became ready.
func (e *hpEnv) advance(d time.Duration) {
	e.clock.Advance(d)
	e.drain()
}

// assertInvariant is the ledger invariant (plan section 5): if Slack may display run data for a
// Slack id under an installation, that pair's ledger row says so.
func (e *hpEnv) assertInvariant() {
	e.t.Helper()
	for k, v := range e.slack.shown() {
		if v.kind != "view" {
			continue
		}
		r, ok := e.store.rowByKey(k)
		if !ok || !r.hasRunData {
			e.t.Errorf("invariant broken: Slack shows run data for %s but its ledger row is %+v (found=%v)", k, r, ok)
		}
	}
}

func (s *hpStore) rowByKey(k string) (hpRow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[k]
	if !ok {
		return hpRow{}, false
	}
	return *r, true
}

func (e *hpEnv) mustRow(slackID string) hpRow {
	e.t.Helper()
	r, ok := e.store.row(e.slack.key, slackID)
	if !ok {
		e.t.Fatalf("no ledger row for %s under %s", slackID, e.slack.key)
	}
	return r
}

// view is what Slack shows slackID under the current installation: default, blank, link or view.
func (e *hpEnv) view(slackID string) string { return e.slack.kind(e.slack.key, slackID) }

// revoke is a link revocation that commits and fires the post-commit hook.
func (e *hpEnv) revoke(slackID string, owner uuid.UUID) {
	e.store.unlink(slackID)
	e.pub.LinkChanged([]string{slackID}, owner)
}

// sequence is the views.publish calls as "<slack id>:<what the view was>".
func sequence(calls []hpCall) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c.slack+":"+c.kind)
	}
	return out
}

func wantSeq(t *testing.T, what string, calls []hpCall, want ...string) {
	t.Helper()
	got := sequence(calls)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("%s: views.publish calls\n got %v\nwant %v", what, got, want)
	}
}

var (
	_ HomeOpenedHandler = (*HomePublisher)(nil)
	_ LinkChangedFunc   = (*HomePublisher)(nil).LinkChanged
)

// ---- construction --------------------------------------------------------------------------

func TestNewHomePublisher_AssertsTheHomeCallsOnThePoster(t *testing.T) {
	e := newHPEnv(t)
	cfg := e.cfg

	cfg.Poster = NewPoster(func(context.Context) (string, error) { return "tok", nil }, nil, NewSlackBudget())
	if _, err := NewHomePublisher(cfg); err != nil {
		t.Fatalf("the production poster must be accepted: %v", err)
	}
	cfg.Poster = &fakePoster{}
	if _, err := NewHomePublisher(cfg); err == nil {
		t.Fatal("a poster without the Home calls must be a construction error")
	}
	cfg.Poster = nil
	if _, err := NewHomePublisher(cfg); err == nil {
		t.Fatal("no poster must be a construction error")
	}
	for name, mutate := range map[string]func(*HomePublisherConfig){
		"no store":  func(c *HomePublisherConfig) { c.Store = nil },
		"no source": func(c *HomePublisherConfig) { c.Source = nil },
	} {
		bad := e.cfg
		mutate(&bad)
		if _, err := newHomePublisher(bad, e.slack); err == nil {
			t.Errorf("%s: want a construction error", name)
		}
	}
}

// ---- example 1: an open, a cold cache, the hash edges (T7, T11) -----------------------------

func TestHomeOpen_ColdOpenBootstrapsThenPublishesInOnePublish(t *testing.T) {
	e := newHPEnv(t)
	e.src.set(hpA, homeExample1())
	e.open("U1", "") // a socket payload with no view key: no event hash, and nothing cached
	e.drain()

	calls := e.slack.calls()
	if len(calls) != 2 {
		t.Fatalf("a cold open made %d views.publish calls, want the blank view and the populated one: %+v", len(calls), calls)
	}
	boot, pub := calls[0], calls[1]
	if boot.populated || boot.kind != "blank" || boot.prio != PriorityStatus {
		t.Errorf("the first call must be the neutral blank view at Status priority: %+v", boot)
	}
	if !pub.populated || pub.kind != "view" || pub.prio != PriorityStatus {
		t.Errorf("the second call must be the populated view at Status priority: %+v", pub)
	}
	if pub.reqHash == "" || pub.reqHash != boot.newHash {
		t.Errorf("the populated view must be conditional on the hash the blank view returned: req %q, blank returned %q", pub.reqHash, boot.newHash)
	}
	if pub.fp != hpFP(homeExample1()) {
		t.Error("the published view is not the render of the owner's Home data")
	}
	if !boot.at.Equal(pub.at) {
		t.Errorf("the bootstrap pair counts as one publish and is not spaced: %v then %v", boot.at, pub.at)
	}
	if e.slack.zeroHash != 0 {
		t.Error("a populated publish was attempted with an empty request hash")
	}
	r := e.mustRow("U1")
	if r.seq != 1 || !r.hasRunData || r.pending || r.userID != hpA || r.gen != "gA" {
		t.Errorf("ledger row after a settled publish: %+v", r)
	}
	if e.src.readsOf(hpA) != 1 {
		t.Errorf("Home read %d times, want once", e.src.readsOf(hpA))
	}
}

func TestHomeOpen_UnlinkedOpenGetsTheLinkViewAndNoHomeRead(t *testing.T) {
	e := newHPEnv(t)
	e.store.unlink("U1")
	e.open("U1", "")
	e.drain()
	wantSeq(t, "an unlinked open", e.slack.calls(), "U1:link")
	if c := e.slack.calls()[0]; c.populated || c.prio != PriorityTelemetry {
		t.Errorf("the courtesy view is an unconditional Telemetry publish: %+v", c)
	}
	if e.src.readCount() != 0 {
		t.Error("an unlinked open must not read any Home data")
	}
	if _, ok := e.store.row(hpInstall, "U1"); ok {
		t.Error("a courtesy view writes no ledger row")
	}
}

func TestHomeCourtesy_LinkViewIsSpacedPerId(t *testing.T) {
	e := newHPEnv(t)
	e.store.unlink("U1")
	e.open("U1", "")
	e.drain()
	e.advance(3 * time.Second)
	e.open("U1", "")
	e.drain()
	if got := len(e.slack.empties("U1")); got != 1 {
		t.Fatalf("%d link views in 3 s, want one per 10 s", got)
	}
	e.advance(7 * time.Second)
	e.open("U1", "")
	e.drain()
	if got := len(e.slack.empties("U1")); got != 2 {
		t.Errorf("%d link views after 10 s, want a second one", got)
	}
}

func TestHomeFingerprint_IdenticalRenderMakesNoCall(t *testing.T) {
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	calls, reads := len(e.slack.calls()), e.src.readsOf(hpA)

	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1")) // Slack reports exactly the view we put there
	e.drain()
	if got := len(e.slack.calls()); got != calls {
		t.Fatalf("an identical render made %d call(s)", got-calls)
	}
	if got := e.src.readsOf(hpA); got != reads+1 {
		t.Errorf("the render needs a Home read: %d reads, want %d", got, reads+1)
	}

	e.src.set(hpA, hpData(50))
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if got := len(e.slack.populated("U1")); got != 2 {
		t.Fatalf("a changed render must publish: %d populated calls", got)
	}
}

func TestHomeBootstrap_HashlessAckRetriesAfterSpacing(t *testing.T) {
	e := newHPEnv(t)
	e.slack.rule(isEmpty, actNoHash, 2, 0) // the first two blank views are acknowledged without a hash
	t0 := e.clock.at()
	e.open("U1", "")
	e.run(time.Minute)

	empties, pops := e.slack.empties("U1"), e.slack.populated("U1")
	if len(empties) != 3 || len(pops) != 1 {
		t.Fatalf("want 3 blank views and 1 populated, got %d and %d", len(empties), len(pops))
	}
	for i, want := range []time.Duration{0, homeSpacing, 2 * homeSpacing} {
		if !empties[i].at.Equal(t0.Add(want)) {
			t.Errorf("blank view %d at +%v, want +%v", i, empties[i].at.Sub(t0), want)
		}
	}
	if pops[0].reqHash != empties[2].newHash {
		t.Errorf("the populated view must carry the hash of the blank view that finally returned one")
	}
}

func TestHomeBootstrap_GivesUpAfterThreeRetries(t *testing.T) {
	e := newHPEnv(t)
	e.slack.rule(isEmpty, actNoHash, -1, 0)
	e.open("U1", "")
	e.run(10 * time.Minute)
	if got := len(e.slack.empties("U1")); got != 1+homeBootstrapRetries {
		t.Errorf("%d blank views, want the first try and %d retries", got, homeBootstrapRetries)
	}
	if got := len(e.slack.populated("U1")); got != 0 {
		t.Errorf("a populated view was published with no hash to be conditional on")
	}
}

func TestHomeClear_HashlessAckStillRecordsTheClearAndForgetsTheHash(t *testing.T) {
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.slack.once(isEmpty, actNoHash)
	e.revoke("U1", hpA)
	e.drain()
	if r := e.mustRow("U1"); r.hasRunData {
		t.Fatalf("a hashless clear acknowledgement must still retire the row: %+v", r)
	}

	e.store.link("U1", hpA, "gA2")
	e.advance(homeSpacing)
	e.open("U1", "")
	e.drain()
	calls := e.slack.calls()
	n := len(calls)
	if calls[n-2].kind != "blank" || !calls[n-1].populated || calls[n-1].reqHash != calls[n-2].newHash {
		t.Errorf("after a hashless acknowledgement the next publish must bootstrap, not reuse the old hash: %v", sequence(calls[n-2:]))
	}
}

// An open whose event hash is older than our latest acknowledged call describes a view we have
// replaced: it must not be used, even when the call that replaced it acknowledged without a hash.
func TestHomeHash_EventHashOlderThanOurLatestAckIsDiscarded(t *testing.T) { // T13, T7
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain() // A's view is up
	e.advance(time.Second)
	e.open("U1", e.slack.hash("U1")) // an open with the hash of the view we put there; held by the spacing
	e.drain()

	e.advance(time.Second)
	e.slack.once(isEmpty, actNoHash) // the view is replaced by a call whose acknowledgement carries no hash
	e.store.link("U1", hpA, "gA2")   // (the same owner, a new generation: the open continues)
	e.pub.LinkChanged([]string{"U1"}, uuid.Nil)
	e.run(30 * time.Second)

	for _, c := range e.slack.calls() {
		if c.outcome == "conflict" {
			t.Errorf("the stale event hash was published against: %+v", c)
		}
	}
	calls := e.slack.calls()
	n := len(calls)
	if !calls[n-1].populated || calls[n-2].kind != "blank" || calls[n-1].reqHash != calls[n-2].newHash {
		t.Errorf("the open must bootstrap instead of using the stale event hash: %v", sequence(calls))
	}
}

// ---- T5, T6: revocation against the fence ---------------------------------------------------

func TestHomeFence_RevocationBeforeTheFenceSendsNothing(t *testing.T) { // T5
	e := newHPEnv(t)
	// The revocation commits while the Home data is being read.
	e.src.onRead = func(uuid.UUID) { e.store.unlink("U1") }
	e.open("U1", e.slack.hash("U1"))
	e.drain()

	if got := len(e.slack.populated("U1")); got != 0 {
		t.Fatalf("%d populated publish(es) after the link was revoked", got)
	}
	if e.store.count("UpsertSlackHomeViewPopulated") != 1 {
		t.Error("the fence did not run")
	}
	if _, ok := e.store.row(hpInstall, "U1"); ok {
		t.Error("the fence wrote a ledger row for a revoked link")
	}
	if e.view("U1") != "link" {
		t.Errorf("Slack shows %q, want the link prompt", e.view("U1"))
	}
	if got := len(e.slack.empties("U1")); got != 1 {
		t.Errorf("%d empty views for one open that raced a revocation, want one link view", got)
	}
}

func TestHomeFence_RevocationAfterTheFenceSendsOnceThenTheClearIsNext(t *testing.T) { // T6
	for _, tc := range []struct {
		name string
		arm  func(e *hpEnv, fire func())
	}{
		{"between the fence and the send", func(e *hpEnv, fire func()) {
			e.store.afterUpsert = func(s string) {
				if s == "U1" {
					fire()
				}
			}
		}},
		{"after the send returns", func(e *hpEnv, fire func()) {
			e.store.onResolve = func(s string) {
				if s == "U1" {
					fire()
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHPEnv(t)
			fired := false
			tc.arm(e, func() {
				if !fired {
					fired = true
					e.revoke("U1", hpA)
				}
			})
			// Other ids have opens queued behind the first one.
			e.open("U1", "")
			e.open("U2", "")
			e.open("U3", "")
			e.drain()

			wantSeq(t, "T6", e.slack.calls(),
				"U1:blank", "U1:view", // one populated send for U1 ...
				"U1:link", // ... and its Clear is the very next views.publish job
				"U2:blank", "U2:view", "U3:blank", "U3:view")
			if e.view("U1") != "link" {
				t.Errorf("U1 ends up showing %q, want the link prompt", e.view("U1"))
			}
			if r := e.mustRow("U1"); r.hasRunData {
				t.Errorf("the cleared row must be retired: %+v", r)
			}
		})
	}
}

// ---- T1 family: late arrivals ---------------------------------------------------------------

func TestHomeLateArrival_ClearBeforeALateRequest(t *testing.T) { // T1
	for _, mode := range []struct {
		name string
		opt  func(*hpOpts)
	}{
		{"fresh hash", func(*hpOpts) {}},
		{"content hash", withContentHash()},
	} {
		t.Run(mode.name+"/definite request: the row retires", func(t *testing.T) {
			e := newHPEnv(t, mode.opt)
			e.open("U1", "")
			e.drain()
			e.src.set(hpA, hpData(11))
			e.advance(homeSpacing)
			e.open("U1", e.slack.hash("U1"))
			e.drain() // a second, acknowledged request
			e.revoke("U1", hpA)
			e.drain()
			if e.view("U1") != "link" {
				t.Fatalf("Slack shows %q after the clear", e.view("U1"))
			}
			if r := e.mustRow("U1"); r.hasRunData {
				t.Errorf("every request is settled, so the clear must retire the row: %+v", r)
			}
		})
		t.Run(mode.name+"/ambiguous request: held 24 hours and re-cleared", func(t *testing.T) {
			e := newHPEnv(t, mode.opt)
			e.open("U1", "")
			e.drain()
			e.src.set(hpA, hpData(11))
			e.slack.once(isPopulated, actErrLate) // the next request is lost in flight and will arrive late
			e.advance(homeSpacing)
			e.open("U1", e.slack.hash("U1"))
			e.drain()
			e.revoke("U1", hpA)
			e.drain()
			if e.view("U1") != "link" {
				t.Fatalf("Slack shows %q after the clear", e.view("U1"))
			}
			if e.slack.applyLate(0) {
				t.Error("the late request overwrote the clear: it carried a hash Slack no longer holds")
			}
			if e.view("U1") != "link" {
				t.Errorf("the late request changed the view to %q", e.view("U1"))
			}
			if r := e.mustRow("U1"); !r.hasRunData || !r.pending {
				t.Fatalf("an ambiguous request must keep the row populated: %+v", r)
			}
			before := len(e.slack.empties("U1"))
			e.run(23 * time.Hour)
			if r := e.mustRow("U1"); !r.hasRunData {
				t.Fatalf("the row was retired inside the 24 hours: %+v", r)
			}
			if got := len(e.slack.empties("U1")); got <= before+10 {
				t.Errorf("the held row was re-cleared only %d times in 23 hours", got-before)
			}
			e.run(2 * time.Hour)
			if r := e.mustRow("U1"); r.hasRunData {
				t.Errorf("the row must retire once the request is 24 hours old: %+v", r)
			}
		})
	}
}

// TestHomeLateArrival_NonceKeepsContentHashesApart: with a hash that depends on content alone, a
// view that comes back to a previous content would come back to a previous hash, and a request that
// was lost earlier would be accepted by Slack's compare-and-set. The nonce makes every applied view
// hash differently.
func TestHomeLateArrival_NonceKeepsContentHashesApart(t *testing.T) { // T1, content-hash fake
	e := newHPEnv(t, withContentHash())
	d := hpData(7)
	e.src.set(hpA, d)
	e.open("U1", "")
	e.drain() // A's view of d is up, with some hash h1

	e.src.set(hpA, hpData(8))
	e.slack.once(isPopulated, actErrLate) // A's next request is lost and will arrive later, carrying h1
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()

	// S moves to B, whose Home renders exactly what A's first view was.
	e.store.link("U1", hpB, "gB2")
	e.src.set(hpB, d)
	e.pub.LinkChanged([]string{"U1"}, hpA)
	e.advance(time.Second)
	e.open("U1", e.slack.hash("U1"))
	e.run(time.Minute)
	if got := e.slack.viewFP(hpInstall, "U1"); got != hpFP(d) || e.view("U1") != "view" {
		t.Fatalf("B's view is not up: %q", e.view("U1"))
	}

	if e.slack.applyLate(0) {
		t.Error("A's lost request applied over B's view: a view with the same content had the same hash")
	}
	if got := e.slack.viewFP(hpInstall, "U1"); got != hpFP(d) {
		t.Error("B's view was replaced by A's late request")
	}
}

func TestHomeLateArrival_AmbiguousRequestIsCarriedIntoLaterRequests(t *testing.T) { // T1c
	e := newHPEnv(t)
	e.slack.once(isPopulated, actErrLost) // seq 1: ambiguous
	e.open("U1", "")
	e.drain()
	r1 := e.mustRow("U1")
	if r1.seq != 1 || !r1.pending {
		t.Fatalf("seq 1 must be pending: %+v", r1)
	}

	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1")) // seq 2: definite
	e.drain()
	r2 := e.mustRow("U1")
	if r2.seq != 2 || r2.pending {
		t.Fatalf("seq 2 must be settled: %+v", r2)
	}
	if r2.ambiguousUntil == nil || !r2.ambiguousUntil.Equal(r1.latestSendAt.Add(24*time.Hour)) {
		t.Fatalf("seq 1's hold must be carried: ambiguous_until %v, want %v", r2.ambiguousUntil, r1.latestSendAt.Add(24*time.Hour))
	}

	e.revoke("U1", hpA)
	e.drain()
	if e.view("U1") != "link" {
		t.Fatalf("Slack shows %q after the clear", e.view("U1"))
	}
	if r := e.mustRow("U1"); !r.hasRunData {
		t.Fatalf("the row was retired although seq 1 is still ambiguous: %+v", r)
	}
	e.run(25 * time.Hour)
	if r := e.mustRow("U1"); r.hasRunData {
		t.Errorf("the row must retire once seq 1's hold passed: %+v", r)
	}
}

func TestHomeLateArrival_RevocationOverwritesAnAmbiguousRequestThatLanded(t *testing.T) { // T1d
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.src.set(hpA, hpData(9))
	e.slack.once(isPopulated, actErrApplied) // applied, but the reply was lost
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if e.view("U1") != "view" {
		t.Fatalf("the ambiguous request did not land: %q", e.view("U1"))
	}
	// Both renders are kind "view": the fingerprint is what shows the ambiguous request replaced
	// the initial Home, so the clear below overwrites a request that really landed.
	if got := e.slack.viewFP(hpInstall, "U1"); got != hpFP(hpData(9)) {
		t.Fatalf("Slack shows fingerprint %q, want the ambiguous request's %q", got, hpFP(hpData(9)))
	}
	e.revoke("U1", hpA)
	e.drain()
	if e.view("U1") != "link" {
		t.Errorf("a request that landed before the clear must be overwritten by it, Slack shows %q", e.view("U1"))
	}
	if r := e.mustRow("U1"); !r.hasRunData {
		t.Errorf("the ambiguous request keeps the row populated: %+v", r)
	}
}

// ---- T2, T3, T4: the ledger survives ---------------------------------------------------------

func TestHomeRestart_StartupPassClearsARevokedHome(t *testing.T) { // T2
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.store.unlink("U1") // revoked by a direct database change: no hook ever fires
	e.restart()          // the process restarts: a fresh publisher over the same database
	claims := e.store.count("ClaimSlackHomeRecheck")
	e.drain()
	if e.store.count("ClaimSlackHomeRecheck") != claims+1 {
		t.Fatal("the startup pass did not run")
	}
	if e.view("U1") != "link" {
		t.Errorf("Slack shows %q after the startup pass", e.view("U1"))
	}
	if r := e.mustRow("U1"); r.hasRunData {
		t.Errorf("the cleared row must be retired: %+v", r)
	}
}

func TestHomeCrash_AfterSlackAcceptsTheStartupPassClears(t *testing.T) { // T3
	e := newHPEnv(t)
	// The process dies right after Slack applied the populated view: no write after the call lands.
	e.slack.afterCall = func(c hpCall) {
		if c.populated {
			e.cancel()
		}
	}
	e.open("U1", "")
	e.drain()
	if e.view("U1") != "view" {
		t.Fatalf("Slack shows %q: the view was not applied", e.view("U1"))
	}
	if r := e.mustRow("U1"); !r.hasRunData || !r.pending {
		t.Fatalf("the row written before the send must survive the crash populated and pending: %+v", r)
	}

	e.slack.afterCall = nil
	e.store.unlink("U1")
	e.restart()
	e.drain()
	if e.view("U1") != "link" {
		t.Errorf("the startup pass left %q on a revoked Home", e.view("U1"))
	}
}

func TestHomeAmbiguousPublish_KeepsTheRowPendingAndTheNextRenderPublishes(t *testing.T) { // T4, T15
	e := newHPEnv(t)
	e.slack.once(isPopulated, actErrLost)
	e.open("U1", "")
	e.drain()
	if r := e.mustRow("U1"); !r.hasRunData || !r.pending {
		t.Fatalf("an ambiguous publish must leave the row populated and pending: %+v", r)
	}
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1")) // the very same render
	e.drain()
	pops := e.slack.populated("U1")
	if len(pops) != 2 || pops[1].outcome != "applied" {
		t.Errorf("after an ambiguous publish the next identical render must publish again: %+v", pops)
	}
}

// After an ambiguous publish Slack may show the new view or the old one, so the last
// acknowledged fingerprint says nothing: reverting to the old render must publish it.
func TestHomeFingerprint_DroppedAfterAnAmbiguousOutcome(t *testing.T) { // T15
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain() // F1 is up and is the last acknowledged fingerprint
	f1 := e.slack.viewFP(hpInstall, "U1")

	e.src.set(hpA, hpData(70))
	e.slack.once(isPopulated, actErrApplied) // F2 is applied, but the reply is lost
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if got := e.slack.viewFP(hpInstall, "U1"); got == f1 {
		t.Fatal("the ambiguous request did not land")
	}

	e.src.set(hpA, hpData(1)) // the Home goes back to F1
	e.advance(homeSpacing)
	e.open("U1", "") // no event hash: only our own record can say whether F1 is on display
	e.drain()
	if got := e.slack.viewFP(hpInstall, "U1"); got != f1 {
		t.Error("the render equal to the last acknowledged one was skipped although an ambiguous publish may have replaced it")
	}
}

func TestHomeFingerprint_EventHashFromBeforeOurAckDoesNotRepair(t *testing.T) { // T15
	e := newHPEnv(t)
	t0 := e.clock.at()
	e.open("U1", "")
	e.drain()
	calls := len(e.slack.calls())
	e.advance(homeSpacing)
	e.pub.OpenedBy("U1", "hStale", hpInstall, t0.Add(-time.Second)) // an event that predates our acknowledged call
	e.drain()
	if got := len(e.slack.calls()); got != calls {
		t.Errorf("a stale event hash made %d call(s)", got-calls)
	}
}

func TestHomeFingerprint_RepairsAfterAnEmptyViewAndOnADifferentEventHash(t *testing.T) { // T15
	t.Run("acknowledged empty view drops the fingerprint", func(t *testing.T) {
		e := newHPEnv(t)
		e.open("U1", "")
		e.drain()
		e.revoke("U1", hpA)
		e.drain()                     // the clear puts the link view up
		e.store.link("U1", hpA, "gA") // the identical link comes back
		e.advance(homeSpacing)
		e.open("U1", e.slack.hash("U1"))
		e.drain()
		if e.view("U1") != "view" {
			t.Errorf("an identical render after an empty view must publish, Slack shows %q", e.view("U1"))
		}
	})
	t.Run("an open with a newer different event hash bypasses the skip", func(t *testing.T) {
		e := newHPEnv(t)
		e.open("U1", "")
		e.drain()
		pops := len(e.slack.populated("U1"))

		e.advance(homeSpacing)
		e.open("U1", e.slack.hash("U1")) // the same view we put there: skipped
		e.drain()
		if got := len(e.slack.populated("U1")); got != pops {
			t.Fatalf("the unchanged open published")
		}

		e.slack.setView(hpInstall, "U1", "default") // something else changed what Slack shows
		e.advance(homeSpacing)
		e.open("U1", e.slack.hash("U1"))
		e.drain()
		if got := len(e.slack.populated("U1")); got != pops+1 || e.view("U1") != "view" {
			t.Errorf("a differing event hash must republish: %d populated calls, view %q", got, e.view("U1"))
		}
	})
}

// ---- T8, T10: rate limit, denial, exhaustion --------------------------------------------------

func TestHomeRateLimit_PublishSettlesAndWakesPastNextAdmit(t *testing.T) { // T8
	e := newHPEnv(t)
	e.slack.rule(isPopulated, actRateLimit, 1, 20*time.Second)
	t0 := e.clock.at()
	e.open("U1", "")
	e.drain()

	pops := e.slack.populated("U1")
	if len(pops) != 1 || pops[0].outcome != "429" {
		t.Fatalf("want one rate limited populated call: %+v", pops)
	}
	if r := e.mustRow("U1"); r.pending {
		t.Errorf("a 429 means not processed: the request must be settled: %+v", r)
	}
	wake, ok := e.pub.nextWake()
	next := e.budget.NextAdmit(MethodViewsPublish, PriorityStatus)
	if !ok || !wake.Equal(next.Add(time.Millisecond)) || !next.Equal(t0.Add(20*time.Second)) {
		t.Fatalf("wake %v, want NextAdmit %v plus 1 ms", wake, next)
	}
	if got := len(e.slack.populated("U1")); got != 1 {
		t.Fatal("published again before the wake")
	}
	e.run(time.Minute)
	pops = e.slack.populated("U1")
	if len(pops) != 2 || pops[1].outcome != "applied" || pops[1].at.Before(wake) {
		t.Errorf("one publish at the wake: %+v", pops)
	}
	if !equalSeqs(e.store.fenceSeqs, []int64{1, 2}) {
		t.Errorf("the resumed job must fence again with a new seq: %v", e.store.fenceSeqs)
	}
}

func equalSeqs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestHomeRateLimit_HookClearRecordsTheFailureAndWakesAtNotBefore(t *testing.T) { // T8
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.slack.rule(isEmpty, actRateLimit, 1, 20*time.Second)
	e.revoke("U1", uuid.Nil) // no owner key: only the clear's own wake can bring it back
	e.drain()

	if r := e.mustRow("U1"); r.attempts != 1 || !r.hasRunData {
		t.Fatalf("a 429 clear is a failed attempt and the row stays populated: %+v", r)
	}
	wake, _ := e.pub.nextWake()
	if want := e.budget.NextAdmit(MethodViewsPublish, PriorityDecision).Add(time.Millisecond); !wake.Equal(want) {
		t.Fatalf("a hook clear wakes at notBefore plus 1 ms: wake %v, want %v", wake, want)
	}
	e.run(time.Minute)
	if e.view("U1") != "link" {
		t.Errorf("the clear never went out: Slack shows %q", e.view("U1"))
	}
}

func TestHomeBudgetDenial_HookClearIsNotAnAttempt(t *testing.T) { // T8
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	for e.budget.Admit(MethodViewsPublish, PriorityDecision) { // exhaust the bucket
	}
	calls := len(e.slack.calls())
	e.revoke("U1", uuid.Nil)
	e.drain()

	if got := len(e.slack.calls()); got != calls {
		t.Fatal("a call was made on an exhausted budget")
	}
	if r := e.mustRow("U1"); r.attempts != 0 || !r.hasRunData {
		t.Errorf("a denial before the call is not an attempt: %+v", r)
	}
	wake, _ := e.pub.nextWake()
	if want := e.budget.NextAdmit(MethodViewsPublish, PriorityDecision).Add(time.Millisecond); !wake.Equal(want) {
		t.Errorf("wake %v, want %v", wake, want)
	}
	e.run(time.Minute)
	if e.view("U1") != "link" {
		t.Errorf("the clear never went out: Slack shows %q", e.view("U1"))
	}
}

func TestHomeRateLimit_PassClearRecordsTheFailureAndSchedulesNoWake(t *testing.T) { // T8
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	t0 := e.clock.at()
	e.store.unlink("U1") // found by the pass, not by a hook
	e.slack.rule(isEmpty, actRateLimit, 1, 20*time.Second)
	e.run(5 * time.Minute)

	if r := e.mustRow("U1"); r.attempts != 1 || !r.hasRunData {
		t.Fatalf("the pass clear made its one attempt and failed: %+v", r)
	}
	wake, ok := e.pub.nextWake()
	if !ok || !wake.Equal(t0.Add(2*homeSweepInterval)) {
		t.Fatalf("a failed pass clear schedules no wake of its own: next wake %v, want the next pass at %v", wake, t0.Add(2*homeSweepInterval))
	}
	e.run(homeSweepInterval)
	if e.view("U1") != "link" {
		t.Errorf("the next pass must retry the clear: Slack shows %q", e.view("U1"))
	}
}

func TestHomeBudget_ExhaustedMakesNoCallUntilTheWake(t *testing.T) { // T10
	e := newHPEnv(t)
	for e.budget.Admit(MethodViewsPublish, PriorityDecision) {
	}
	e.open("U1", "")
	e.drain()
	if e.src.readCount() != 0 || len(e.slack.calls()) != 0 {
		t.Fatalf("under exhaustion: %d Home reads, %d calls", e.src.readCount(), len(e.slack.calls()))
	}
	wake, _ := e.pub.nextWake()
	if want := e.budget.NextAdmit(MethodViewsPublish, PriorityStatus).Add(time.Millisecond); !wake.Equal(want) {
		t.Fatalf("wake %v, want %v", wake, want)
	}
	e.run(time.Minute)
	// At the wake the bucket holds exactly the Status reserve, the bootstrap spends one token, so
	// the pre-fence gate defers once more and the open finishes after the Home-read spacing.
	calls := e.slack.calls()
	if len(calls) == 0 || calls[0].at.Before(wake) || len(e.slack.populated("U1")) != 1 {
		t.Errorf("the job must resume at its wake and finish: %+v", calls)
	}
}

// ---- T9: spacing -----------------------------------------------------------------------------

func TestHomeSpacing_TwelveOpensInTenSecondsCoalesceIntoOnePublish(t *testing.T) { // T9
	e := newHPEnv(t)
	t0 := e.clock.at()
	for i := 0; i < 12; i++ {
		e.src.set(hpA, hpData(20+i))
		e.open("U1", e.slack.hash("U1"))
		e.drain()
		e.clock.Advance(800 * time.Millisecond)
	}
	e.run(15 * time.Second)

	pops := e.slack.populated("U1")
	if len(pops) != 2 {
		t.Fatalf("%d publishes for 12 opens inside 10 s, want the first and one coalesced: %+v", len(pops), pops)
	}
	if !pops[0].at.Equal(t0) || !pops[1].at.Equal(t0.Add(homeSpacing)) {
		t.Errorf("publishes at %v and %v, want +0 and +10 s", pops[0].at.Sub(t0), pops[1].at.Sub(t0))
	}
	if pops[1].fp != hpFP(hpData(31)) {
		t.Error("the coalesced publish must carry the latest state")
	}
}

func TestHomeSpacing_PopulatedAttemptsAreAtLeastTenSecondsApart(t *testing.T) { // T9
	e := newHPEnv(t)
	for i := 0; i < 40; i++ {
		e.src.set(hpA, hpData(100+i))
		e.open("U1", e.slack.hash("U1"))
		e.drain()
		e.run(2 * time.Second)
	}
	e.run(30 * time.Second)
	pops := e.slack.populated("U1")
	if len(pops) < 5 {
		t.Fatalf("only %d publishes", len(pops))
	}
	for i := 1; i < len(pops); i++ {
		if d := pops[i].at.Sub(pops[i-1].at); d < homeSpacing {
			t.Errorf("publishes %d and %d are %v apart", i-1, i, d)
		}
	}
}

func TestHomeSpacing_ClearsAreExempt(t *testing.T) { // T9 (x)
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.advance(2 * time.Second)
	t2 := e.clock.at()
	e.revoke("U1", hpA)
	e.drain()
	last := e.slack.calls()[len(e.slack.calls())-1]
	if last.kind != "link" || !last.at.Equal(t2) {
		t.Errorf("a clear must go out at once, not after the spacing: %+v", last)
	}
}

func TestHomeSpacing_ConflictRerunIsExemptAndRebootstraps(t *testing.T) { // T9 (z), T11
	e := newHPEnv(t)
	e.slack.once(isPopulated, actConflict)
	t0 := e.clock.at()
	e.open("U1", "")
	e.drain()
	calls := e.slack.calls()
	wantSeq(t, "a conflict re-run", calls, "U1:blank", "U1:view", "U1:blank", "U1:view")
	for i, c := range calls {
		if !c.at.Equal(t0) {
			t.Errorf("call %d at +%v: the conflict re-run is exempt from spacing", i, c.at.Sub(t0))
		}
	}
	if calls[1].outcome != "conflict" || calls[3].outcome != "applied" {
		t.Errorf("outcomes: %s then %s", calls[1].outcome, calls[3].outcome)
	}
	if calls[3].reqHash != calls[2].newHash {
		t.Error("the re-run must publish on the hash of its own bootstrap, from the cleared cache")
	}
}

func TestHomeConflict_NaturalHashConflictRerunsFromTheClearedCache(t *testing.T) { // T11
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.slack.setView(hpInstall, "U1", "default") // something else changed the view: our cached hash is stale
	e.src.set(hpA, hpData(60))
	e.advance(homeSpacing)
	e.open("U1", "") // no event hash: the open must use what it cached
	e.drain()
	calls := e.slack.calls()
	n := len(calls)
	wantSeq(t, "natural conflict", calls[n-3:], "U1:view", "U1:blank", "U1:view")
	if calls[n-3].outcome != "conflict" || calls[n-1].outcome != "applied" {
		t.Errorf("outcomes %s, %s", calls[n-3].outcome, calls[n-1].outcome)
	}
	if e.slack.viewFP(hpInstall, "U1") != hpFP(hpData(60)) {
		t.Error("the re-run did not publish the current Home")
	}
}

// ---- T12, T13: relink ------------------------------------------------------------------------

func TestHomeStaleClears_NeverWipeALegitimateView(t *testing.T) { // T12
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain() // A's Home is up
	e.advance(time.Second)
	e.store.link("U1", hpB, "gB1") // S is relinked to B; no hook has fired yet
	e.open("U1", e.slack.hash("U1"))
	e.run(40 * time.Second) // the open finishes without another event (T13)
	if got := e.slack.viewFP(hpInstall, "U1"); got != hpFP(hpData(2)) {
		t.Fatalf("B's Home is not up: Slack shows %q", e.view("U1"))
	}
	before := len(e.slack.calls())

	// A delayed LinkChanged: the recheck sees the row owned by the current link.
	e.pub.LinkChanged([]string{"U1"}, hpA)
	e.drain()
	// A pass mismatch computed before the relink.
	e.store.forceMismatch["U1"] = true
	e.run(homeSweepInterval)
	if e.store.count("ClaimSlackHomeRecheck") < 2 {
		t.Fatal("the pass did not run")
	}
	// A clear for a linked id that has no run data.
	e.pub.LinkChanged([]string{"U3"}, uuid.Nil)
	e.drain()
	if got := len(e.slack.calls()); got != before {
		t.Fatalf("stale clears made %d empty view call(s): %v", got-before, sequence(e.slack.calls()[before:]))
	}

	// B's fingerprint survived all of it: an identical open publishes nothing.
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if got := len(e.slack.calls()); got != before {
		t.Errorf("the fingerprint was lost: %d call(s)", got-before)
	}
}

func handoffEnv(t *testing.T, offset time.Duration) (*hpEnv, time.Time, hpRow) {
	t.Helper()
	e := newHPEnv(t)
	e.store.offset = offset
	t0 := e.clock.at()
	e.slack.once(isPopulated, actErrLost) // A's publish is ambiguous
	e.open("U1", "")
	e.drain()
	first := e.mustRow("U1")
	if !first.pending {
		t.Fatalf("A's ambiguous publish must be pending: %+v", first)
	}
	e.advance(time.Second)
	e.store.link("U1", hpB, "gB1") // S is relinked to B, who opens Home
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if e.src.readsOf(hpB) != 0 {
		t.Fatal("B's open must wait for the Home-read spacing")
	}
	return e, t0, first
}

func TestHomeHandoff_RelinkedOpenFinishesWithoutAnotherOpen(t *testing.T) { // T13
	for _, off := range []time.Duration{0, 10 * time.Second, -10 * time.Second} {
		t.Run(fmt.Sprintf("database clock offset %v", off), func(t *testing.T) {
			e, t0, first := handoffEnv(t, off)
			e.advance(9 * time.Second) // t0+10 s: B's read; the fence is refused; the inline clear is inside A's window
			wake, _ := e.pub.nextWake()
			if want := t0.Add(21 * time.Second); !wake.Equal(want) {
				t.Fatalf("B's open must wait window_remaining + 1 s: wake %v, want %v", wake.Sub(t0), want.Sub(t0))
			}
			if got := len(e.slack.populated("U1")); got != 1 {
				t.Fatalf("B was published inside A's send window")
			}
			e.run(20 * time.Second)

			pops := e.slack.populated("U1")
			if len(pops) != 2 {
				t.Fatalf("B's open never finished: %v", sequence(e.slack.calls()))
			}
			pb := pops[1]
			if !pb.at.Equal(t0.Add(21*time.Second)) || pb.outcome != "applied" {
				t.Errorf("B's publish: %+v", pb)
			}
			clears := e.slack.callsWhere(func(c hpCall) bool { return c.kind == "blank" && c.at.After(t0) })
			if len(clears) != 2 || pb.reqHash != clears[1].newHash {
				t.Errorf("B must publish on the hash of the newest clear (no hash_conflict): %+v", clears)
			}
			for _, c := range e.slack.calls() {
				if c.outcome == "conflict" {
					t.Errorf("a hash_conflict happened: %+v", c)
				}
			}
			r := e.mustRow("U1")
			if r.userID != hpB || r.gen != "gB1" || r.seq != 2 || r.pending || !r.hasRunData {
				t.Errorf("row after the handoff: %+v", r)
			}
			if r.ambiguousUntil == nil || !r.ambiguousUntil.Equal(first.latestSendAt.Add(24*time.Hour)) {
				t.Errorf("A's request must stay held: ambiguous_until %v", r.ambiguousUntil)
			}
			if e.slack.viewFP(hpInstall, "U1") != hpFP(hpData(2)) {
				t.Error("Slack does not show B's Home")
			}
		})
	}
}

func TestHomeHandoff_VariantsEndWithoutAPublishOrWithTheRightOne(t *testing.T) { // T13
	t.Run("unlinked during the wait: Clear, no publish", func(t *testing.T) {
		e, _, _ := handoffEnv(t, 0)
		e.advance(9 * time.Second)
		e.advance(5 * time.Second)
		e.store.unlink("U1")
		e.run(30 * time.Second)
		if got := len(e.slack.populated("U1")); got != 1 {
			t.Errorf("a populated view was published for a link that was revoked during the wait: %d", got)
		}
		if e.view("U1") != "link" {
			t.Errorf("Slack shows %q, want the link prompt", e.view("U1"))
		}
	})
	t.Run("the inline clear is dropped by its recheck: the open re-runs from step 2", func(t *testing.T) {
		e, t0, _ := handoffEnv(t, 0)
		fired := false
		e.store.onGetView = func(string) { // at the inline clear's ledger read S is relinked back to A
			if !fired {
				fired = true
				e.store.link("U1", hpA, "gA")
			}
		}
		e.run(30 * time.Second)
		pops := e.slack.populated("U1")
		if len(pops) != 2 || pops[1].fp != hpFP(hpData(1)) || !pops[1].at.Equal(t0.Add(20*time.Second)) {
			t.Fatalf("the open must re-run as A's, after the spacing: %+v", pops)
		}
		if got := len(e.slack.empties("U1")); got != 1 {
			t.Errorf("a dropped clear sends nothing: %d blank views", got)
		}
	})
}

// With a short send window the inline clear goes out after A's window closed, so B's fence can take
// the row over at once: the open re-runs from step 2 without waiting.
func TestHomeHandoff_ClearSentAfterTheWindowReRunsWithoutWaiting(t *testing.T) { // T13 (3)
	e := newHPEnv(t, withTimeout(time.Second)) // the send window is 1 s + 5 s
	t0 := e.clock.at()
	e.slack.once(isPopulated, actErrLost)
	e.open("U1", "")
	e.drain()
	if r := e.mustRow("U1"); r.latestSendAt.Sub(r.publishedAt) != 6*time.Second {
		t.Fatalf("send window %v, want SlackHTTPTimeout + 5 s", r.latestSendAt.Sub(r.publishedAt))
	}
	e.advance(time.Second)
	e.store.link("U1", hpB, "gB1")
	e.open("U1", e.slack.hash("U1"))
	e.run(30 * time.Second)

	pops := e.slack.populated("U1")
	if len(pops) != 2 || pops[1].fp != hpFP(hpData(2)) {
		t.Fatalf("B's open never finished: %v", sequence(e.slack.calls()))
	}
	// t0+10: B's read, the refused fence, the clear (after the window); the Home-read spacing makes
	// the re-run wait until t0+20. No wait for a window.
	if !pops[1].at.Equal(t0.Add(2 * homeSpacing)) {
		t.Errorf("B published at +%v, want +20 s (spacing only)", pops[1].at.Sub(t0))
	}
	if got := len(e.slack.callsWhere(func(c hpCall) bool { return c.kind == "blank" && c.at.After(t0) })); got != 1 {
		t.Errorf("%d clears, want exactly one", got)
	}
}

func TestHomeHandoff_IsBoundedToTwoRounds(t *testing.T) { // T13
	e := newHPEnv(t)
	e.store.fenceNoRows = true
	e.open("U1", e.slack.hash("U1"))
	e.run(2 * time.Minute)
	if got := e.store.count("UpsertSlackHomeViewPopulated"); got != 1+homeHandoffRounds {
		t.Errorf("%d fence attempts, want the first and %d re-runs", got, homeHandoffRounds)
	}
	if got := len(e.slack.populated("U1")); got != 0 {
		t.Errorf("a populated view was sent without a fence")
	}
}

// ---- T14: install binding --------------------------------------------------------------------

func TestHomeInstallBinding_RoutedOpenWithNoViewKeyPublishesViaBootstrap(t *testing.T) { // T14
	e := newHPEnv(t)
	routeEventsAPI(e.ctx, EventHandlers{Home: e.pub}, homeEvent(openedHome("U1"), "A1", grid))
	e.drain()
	wantSeq(t, "a routed open", e.slack.calls(), "U1:blank", "U1:view")
}

func TestHomeInstallBinding_OpenForAnotherInstallationIsDroppedBeforeAnyRead(t *testing.T) { // T14
	e := newHPEnv(t)
	e.open("U1", "") // origin: installation A1, queued with no view hash
	e.slack.setKey("E1|T1|A2")
	resolves := e.store.count("ResolveSlackHomeLink")
	e.drain() // the token was switched: the job now runs under A2

	if got := e.store.count("ResolveSlackHomeLink"); got != resolves {
		t.Errorf("the open resolved a link after the token switch (%d call(s)): the origin must be checked first", got-resolves)
	}
	if e.src.readCount() != 0 || len(e.slack.calls()) != 0 {
		t.Errorf("%d Home reads and %d publishes for an open of another installation", e.src.readCount(), len(e.slack.calls()))
	}
	if e.resetCount() != 2 {
		t.Errorf("the delivery verifier was reset %d times, want once per installation", e.resetCount())
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "another installation dropped") || strings.Contains(logs, "U1") {
		t.Errorf("only a count is logged for the dropped open:\n%s", logs)
	}

	e.open("U1", "") // an open of the current installation, hashless
	e.drain()
	wantSeq(t, "a same-origin hashless open", e.slack.calls(), "U1:blank", "U1:view")
}

func TestHomeInstallBinding_EventsWithoutExactlyOneAuthorizationAreNotRouted(t *testing.T) { // T14
	e := newHPEnv(t)
	routeEventsAPI(e.ctx, EventHandlers{Home: e.pub}, homeEvent(openedHome("U1"), "A1"))
	routeEventsAPI(e.ctx, EventHandlers{Home: e.pub}, homeEvent(openedHome("U1"), "A1", grid, grid))
	e.drain()
	if len(e.slack.calls()) != 0 || e.src.readCount() != 0 {
		t.Error("an event with zero or two authorizations produced work")
	}
}

// When the bot token moves to another app of the same workspace, the view hash and the fingerprint
// remembered per Slack id describe the old installation's view: an identical render must still be
// published under the new one, with no hash carried over, and the delivery verifier is reset.
func TestHomeInstallBinding_NewInstallationForgetsHashesAndFingerprints(t *testing.T) { // T14
	const keyB = "E1|T1|A2"
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	hashA := e.slack.hash("U1") // the hash our last acknowledged call returned under A
	fpA := e.slack.viewFP(hpInstall, "U1")
	if len(e.slack.populated("U1")) != 1 || hashA == "" || fpA == "" {
		t.Fatalf("setup: want one populated publish under A, got %d (hash %q, fingerprint %q)", len(e.slack.populated("U1")), hashA, fpA)
	}
	resets := e.resetCount()

	e.slack.setKey(keyB)
	e.advance(homeSpacing) // spacing must not be what defers the open
	e.pub.OpenedBy("U1", "", keyB, e.clock.at())
	e.drain()

	if got := e.resetCount(); got != resets+1 {
		t.Errorf("the delivery verifier was reset %d time(s) by the installation change, want 1", got-resets)
	}
	pops := e.slack.callsWhere(func(c hpCall) bool { return c.populated && c.slack == "U1" && c.install == keyB })
	if len(pops) != 1 {
		t.Fatalf("an identical render under the new installation made %d populated publish(es), want 1: A's fingerprint must not skip it", len(pops))
	}
	if pops[0].fp != fpA {
		t.Errorf("setup: the render under the new installation differs from A's (%q, %q)", pops[0].fp, fpA)
	}
	if pops[0].reqHash == hashA {
		t.Errorf("the publish under the new installation carried A's remembered hash %q", hashA)
	}
	if r, ok := e.store.row(keyB, "U1"); !ok || !r.hasRunData {
		t.Errorf("no populated ledger row under the new installation: %+v found=%v", r, ok)
	}
}

func TestHomeTokenSwitch_BetweenPopulateAndClearLeavesTheOldInstallRowUntouched(t *testing.T) {
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	old := e.mustRow("U1")

	e.slack.setKey("E1|T1|A2") // the token now belongs to another installation
	e.revoke("U1", hpA)
	e.drain()
	after, _ := e.store.row(hpInstall, "U1")
	if after.hasRunData != old.hasRunData || after.seq != old.seq || after.pending != old.pending || after.attempts != old.attempts ||
		after.checkedAt != nil || after.lastClearAt != nil {
		t.Errorf("the other installation's row was touched: %+v then %+v", old, after)
	}
	if _, ok := e.store.row("E1|T1|A2", "U1"); ok {
		t.Error("a courtesy view wrote a ledger row")
	}
	if e.slack.kind(hpInstall, "U1") != "view" {
		t.Error("the old installation's view was changed through the new token")
	}

	e.slack.setKey(hpInstall) // the old token is back: its next pass clears its own row
	e.run(homeSweepInterval + time.Minute)
	if e.slack.kind(hpInstall, "U1") != "link" {
		t.Errorf("the old installation's Home was never cleared: %q", e.slack.kind(hpInstall, "U1"))
	}
}

// ---- T16, ordering ----------------------------------------------------------------------------

func seedMismatchedRow(e *hpEnv, id string, attempts int32) {
	e.store.seed(hpRow{install: hpInstall, slack: id, userID: hpA, gen: "gOld", hasRunData: true, seq: 1,
		attempts: attempts, publishedAt: e.clock.at().Add(-time.Hour), latestSendAt: e.clock.at().Add(-time.Hour)})
	e.slack.setView(hpInstall, id, "view")
}

func TestHomeClearPriority_RowClearsBeforeTheNextOpen(t *testing.T) { // T16
	e := newHPEnv(t, withoutStartup())
	seedMismatchedRow(e, "U9", 3)
	for _, id := range []string{"U1", "U2", "U3"} {
		e.open(id, "")
	}
	e.drain()
	calls := e.slack.calls()
	if len(calls) == 0 || calls[0].slack != "U9" || calls[0].kind != "link" || calls[0].prio != PriorityDecision {
		t.Fatalf("the failed row must clear (at Decision priority) before any open: %v", sequence(calls))
	}
	if r := e.mustRow("U9"); r.hasRunData || r.attempts != 0 {
		t.Errorf("row after the clear: %+v", r)
	}
}

func TestHomeOrder_HookClearsRunBeforeRecheckClears(t *testing.T) {
	e := newHPEnv(t, withoutStartup())
	seedMismatchedRow(e, "U9", 0)
	e.pub.step(e.ctx) // the startup pass queues a re-check clear for U9
	seedMismatchedRow(e, "U7", 0)
	e.pub.LinkChanged([]string{"U7"}, uuid.Nil)
	e.drain()
	wantSeq(t, "hook before re-check", e.slack.calls(), "U7:link", "U9:link")
}

// A due repair pass and an open take turns (step's lastWasPass): an open runs between the passes of
// a multi-pass sweep instead of waiting for the sweep to finish, and a run of opens cannot starve
// the sweep of its next pass. No row is mismatched, so no re-check clear is queued to run in between.
func TestHomeOrder_OpensAndSweepPassesAlternate(t *testing.T) {
	e := newHPEnv(t, withoutBudget(), withoutStartup())
	for i := 0; i < 2*HomeRecheckBatch+50; i++ { // three passes
		id := fmt.Sprintf("UR%03d", i)
		e.store.link(id, hpA, "gA")
		e.store.seed(hpRow{install: hpInstall, slack: id, userID: hpA, gen: "gA", hasRunData: true, seq: 1,
			publishedAt: e.clock.at().Add(-time.Hour), latestSendAt: e.clock.at().Add(-time.Hour)})
	}
	e.store.link("U4", hpA, "gA")
	e.store.link("U5", hpB, "gB")
	for _, id := range []string{"U1", "U2", "U3", "U4", "U5"} {
		e.open(id, "")
	}

	var order []string
	claims, pops := 0, 0
	for i := 0; i < 50 && e.pub.step(e.ctx); i++ {
		if n := e.store.count("ClaimSlackHomeRecheck"); n != claims {
			claims = n
			order = append(order, "pass")
		}
		if n := len(e.slack.callsWhere(isPopulated)); n != pops {
			pops = n
			order = append(order, "open")
		}
	}
	const want = "pass open pass open pass open open open"
	if got := strings.Join(order, " "); got != want {
		t.Errorf("job order\n got %s\nwant %s", got, want)
	}
}

func TestHomeSweep_MismatchedRowsBeyondOnePassAreAllCleared(t *testing.T) {
	e := newHPEnv(t, withoutBudget(), withoutStartup())
	const rows = 250
	for i := 0; i < rows; i++ {
		seedMismatchedRow(e, fmt.Sprintf("UR%03d", i), 0)
	}
	e.drain()
	if got := e.store.count("ClaimSlackHomeRecheck"); got != 2 {
		t.Errorf("%d passes for %d rows at %d per pass, want 2", got, rows, HomeRecheckBatch)
	}
	for _, r := range e.store.allRows() {
		if r.hasRunData {
			t.Fatalf("row %s is still populated", r.slack)
		}
		if got := len(e.slack.empties(r.slack)); got != 1 {
			t.Fatalf("row %s was cleared %d times", r.slack, got)
		}
	}
}

func TestHomeSweep_FailingClearsAreTriedOncePerPass(t *testing.T) {
	e := newHPEnv(t, withoutBudget(), withoutStartup())
	e.slack.rule(isEmpty, actErrLost, -1, 0)
	const rows = 250
	for i := 0; i < rows; i++ {
		seedMismatchedRow(e, fmt.Sprintf("UR%03d", i), 0)
	}
	e.drain()
	if got := len(e.slack.calls()); got != rows {
		t.Errorf("%d clear attempts in one sweep over %d failing rows, want one each", got, rows)
	}
	for _, r := range e.store.allRows() {
		if !r.hasRunData || r.attempts != 1 {
			t.Fatalf("row %s must stay populated with one failed attempt: %+v", r.slack, r)
		}
	}
	e.slack.mu.Lock()
	e.slack.rules = nil
	e.slack.mu.Unlock()
	e.run(homeSweepInterval + time.Minute)
	for _, r := range e.store.allRows() {
		if r.hasRunData {
			t.Fatalf("the next pass must retry: row %s is still populated", r.slack)
		}
	}
}

// ---- T17, T18: recheck robustness, the owner key -----------------------------------------------

func offsets(times []time.Time, from time.Time) []time.Duration {
	var out []time.Duration
	for _, t := range times {
		out = append(out, t.Sub(from))
	}
	return out
}

func TestHomeRecheck_ReadErrorKeepsTheClearPendingWithBackoff(t *testing.T) { // T17
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.store.unlink("U1")
	e.store.failN["GetSlackHomeView"] = 3
	calls := len(e.slack.calls())
	t0 := e.clock.at()
	e.pub.LinkChanged([]string{"U1"}, uuid.Nil)
	e.run(2 * time.Minute)

	got := offsets(e.store.callTimes("GetSlackHomeView"), t0)
	want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 35 * time.Second} // 5 s, doubling
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("ledger read attempts at %v, want %v", got, want)
	}
	if n := len(e.slack.calls()) - calls; n != 1 || e.view("U1") != "link" {
		t.Errorf("a read error must not be read as an absent row: %d calls after the recovered read, view %q", n, e.view("U1"))
	}
}

func TestHomeRecheck_PersistentReadErrorDoesNotSpin(t *testing.T) { // T17
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.store.unlink("U1")
	e.store.errs["GetSlackHomeView"] = errHPDB
	calls := len(e.slack.calls())
	e.pub.LinkChanged([]string{"U1"}, uuid.Nil)
	e.run(10 * time.Minute)
	if n := e.store.count("GetSlackHomeView"); n < 5 || n > 20 {
		t.Errorf("%d ledger reads in 10 minutes of a database outage, want a backoff of roughly 13", n)
	}
	if len(e.slack.calls()) != calls {
		t.Error("a call was made while the ledger was unreadable")
	}
	delete(e.store.errs, "GetSlackHomeView")
	e.run(2 * time.Minute)
	if e.view("U1") != "link" {
		t.Errorf("the clear must complete once the database is back: %q", e.view("U1"))
	}
}

func TestHomeRecheck_OwnerListErrorRequeuesTheOwnerKeyWithBackoff(t *testing.T) { // T17
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.store.unlink("U1")
	e.store.link("U5", hpA, "gA2")
	e.store.failN["ListSlackHomeViewsForOwner"] = 2
	t0 := e.clock.at()
	e.pub.LinkChanged([]string{"U5"}, hpA)
	e.run(time.Minute)

	got := offsets(e.store.callTimes("ListSlackHomeViewsForOwner"), t0)
	want := []time.Duration{0, 5 * time.Second, 15 * time.Second}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("owner list attempts at %v, want %v", got, want)
	}
	if e.view("U1") != "link" {
		t.Errorf("the owner key never cleared the owner's row: %q", e.view("U1"))
	}
}

// A failed owner recheck whose retry finds the owner queue full cannot be re-queued: it must ask for
// a repair sweep (plan section 5, inputs) instead of losing the owner's rows until the next period.
func TestHomeRecheck_OwnerRetryWithAFullQueueRequestsASweep(t *testing.T) { // T17
	e := newHPEnv(t, withoutBudget())
	e.open("U1", "")
	e.drain() // A's Home is up at U1
	e.store.unlink("U1")
	e.store.failN["ListSlackHomeViewsForOwner"] = 1
	filled := false
	e.store.onListOwner = func(uuid.UUID) { // other owners queue up while A's list is in flight
		if filled {
			return
		}
		filled = true
		for i := 0; i < homeInputCap; i++ {
			e.pub.LinkChanged(nil, homeUUID(1000+i))
		}
	}
	claims := e.store.count("ClaimSlackHomeRecheck")
	e.pub.LinkChanged(nil, hpA) // only the owner key names A: no Slack id is queued
	e.drain()                   // no time passes: only a requested sweep can run now

	if got := e.store.count("ClaimSlackHomeRecheck"); got != claims+1 {
		t.Errorf("%d repair pass(es) after the owner retry was dropped, want one", got-claims)
	}
	if e.view("U1") != "link" {
		t.Errorf("A's row was lost with the dropped owner retry: Slack shows %q", e.view("U1"))
	}
	if logs := e.logs.String(); !strings.Contains(logs, "home repair sweep requested") || !strings.Contains(logs, "dropped_inputs=1") {
		t.Errorf("the requested sweep was not logged with the dropped input:\n%s", logs)
	}
}

func TestHomeRecheck_HookFiredMidRecheckIsRequeued(t *testing.T) { // T17
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	e.store.unlink("U1")
	fired := false
	e.store.onGetView = func(string) {
		if !fired {
			fired = true
			e.pub.LinkChanged([]string{"U1"}, uuid.Nil) // a hook for the same id, in the middle of its recheck
		}
	}
	e.pub.LinkChanged([]string{"U1"}, uuid.Nil)
	e.drain()
	if got := e.store.count("GetSlackHomeView"); got != 2 {
		t.Errorf("%d rechecks, want the first and the one the mid-recheck hook queued", got)
	}
}

func TestHomeOwnerKey_ClearsTheOwnersRowWhenTheHookNamedAStaleId(t *testing.T) { // T18
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain() // A's Home is up at U1
	e.store.unlink("U1")
	e.store.link("U5", hpA, "gA2") // A relinked to U5
	e.pub.LinkChanged([]string{"U5"}, hpA)
	e.drain()
	if e.view("U1") != "link" {
		t.Errorf("the owner key must find A's row at U1: Slack shows %q", e.view("U1"))
	}
}

// ---- T19: the gate and the deadline ------------------------------------------------------------

func TestHomeGate_FullBucketAdmitsTheHomeReadAndEmptyBucketDoesNot(t *testing.T) { // T19
	t.Run("full bucket", func(t *testing.T) {
		e := newHPEnv(t)
		e.clock.tick = time.Millisecond // the budget and the publisher share a clock that moves on every read
		e.open("U1", "")
		e.drain()
		if e.src.readsOf(hpA) != 1 || len(e.slack.populated("U1")) != 1 {
			t.Errorf("a full bucket must admit the read and the publish: %d reads, %d publishes", e.src.readsOf(hpA), len(e.slack.populated("U1")))
		}
	})
	t.Run("empty bucket", func(t *testing.T) {
		e := newHPEnv(t)
		e.clock.tick = time.Millisecond
		for e.budget.Admit(MethodViewsPublish, PriorityDecision) {
		}
		e.open("U1", "")
		e.drain()
		if e.src.readCount() != 0 {
			t.Errorf("%d Home reads on an empty bucket", e.src.readCount())
		}
	})
}

func TestHomeGate_PreFenceGateDefersWithoutFencing(t *testing.T) { // T19
	e := newHPEnv(t)
	for e.budget.Admit(MethodViewsPublish, PriorityDecision) { // the bucket is left at exactly zero
	}
	// 5.33 tokens: enough for the Status reserve of 5 at the pre-read gate, but the bootstrap spends one.
	e.clock.Advance(4 * time.Second)
	e.open("U1", "")
	e.drain()
	wantSeq(t, "only the bootstrap fits", e.slack.calls(), "U1:blank")
	if len(e.store.fenceSeqs) != 0 {
		t.Errorf("the publisher fenced (seqs %v) although the budget could no longer admit the send", e.store.fenceSeqs)
	}
	e.run(time.Minute)
	if len(e.slack.populated("U1")) != 1 {
		t.Error("the open never finished")
	}
}

func TestHomeSend_DeniedAfterTheFenceSettlesAndRefencesWithANewSeq(t *testing.T) { // T19
	e := newHPEnv(t)
	e.slack.once(isPopulated, actDeny) // the budget refuses at the send, which the pre-fence gate should have made impossible
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if len(e.slack.populated("U1")) != 0 || e.slack.denied != 1 {
		t.Fatalf("nothing may be sent when Admit refuses: %d calls, %d denials", len(e.slack.populated("U1")), e.slack.denied)
	}
	if r := e.mustRow("U1"); r.pending {
		t.Errorf("a request that was never sent must be settled as not processed: %+v", r)
	}
	e.run(time.Minute)
	if !equalSeqs(e.store.fenceSeqs, []int64{1, 2}) || len(e.slack.populated("U1")) != 1 {
		t.Errorf("the resumed job must fence again: seqs %v, %d publishes", e.store.fenceSeqs, len(e.slack.populated("U1")))
	}
}

func TestHomeSend_DeadlineStaysAnchoredBeforeTheFence(t *testing.T) { // T19
	e := newHPEnv(t)
	e.store.afterUpsert = func(string) { e.clock.Advance(6 * time.Second) } // the fence statement returned after 6 s
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	pops := e.slack.populated("U1")
	if len(pops) != 1 {
		t.Fatalf("%d publishes", len(pops))
	}
	if d := pops[0].deadlineIn; d > 9*time.Second || d < 8*time.Second {
		t.Errorf("send deadline in %v, want about 9 s: t0 + SlackHTTPTimeout (15 s), anchored before the fence", d)
	}
	if r := e.mustRow("U1"); r.latestSendAt.Sub(r.publishedAt) != 20*time.Second {
		t.Errorf("the recorded send window is %v, want SlackHTTPTimeout + 5 s", r.latestSendAt.Sub(r.publishedAt))
	}
}

func TestHomeSend_FenceReturningAfterTheDeadlineSendsNothing(t *testing.T) { // T19
	e := newHPEnv(t)
	n := 0
	e.store.afterUpsert = func(string) {
		if n++; n == 1 {
			e.clock.Advance(16 * time.Second)
		}
	}
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if len(e.slack.populated("U1")) != 0 {
		t.Fatal("a send was started after its deadline had passed")
	}
	if r := e.mustRow("U1"); r.pending || !r.hasRunData {
		t.Errorf("the unsent request must be settled and the row stay populated: %+v", r)
	}
	e.run(time.Minute)
	if len(e.slack.populated("U1")) != 1 || !equalSeqs(e.store.fenceSeqs, []int64{1, 2}) {
		t.Errorf("the job must resume with a new fence: seqs %v", e.store.fenceSeqs)
	}
}

func TestHomeFence_ErrorSendsNothingAndRetriesWithBackoff(t *testing.T) { // commit ordering
	e := newHPEnv(t)
	e.store.errs["UpsertSlackHomeViewPopulated"] = errHPDB
	e.open("U1", e.slack.hash("U1"))
	e.run(30 * time.Second)
	if len(e.slack.populated("U1")) != 0 {
		t.Fatal("a populated publish was sent although the fence failed")
	}
	if n := e.store.count("UpsertSlackHomeViewPopulated"); n < 2 || n > 4 {
		t.Errorf("%d fence attempts in 30 s, want a backoff", n)
	}
	delete(e.store.errs, "UpsertSlackHomeViewPopulated")
	e.run(2 * time.Minute)
	if len(e.slack.populated("U1")) != 1 {
		t.Errorf("the open never finished once the database was back")
	}
}

func TestHomeRead_HomeSourceErrorDefersWithBackoff(t *testing.T) {
	e := newHPEnv(t)
	e.src.err = errHPDB
	e.open("U1", "")
	e.run(10 * time.Second)
	if len(e.slack.calls()) != 0 {
		t.Error("a call was made without Home data")
	}
	e.src.err = nil
	e.run(time.Minute)
	if len(e.slack.populated("U1")) != 1 {
		t.Error("the open never finished once the Home read worked")
	}
}

// ---- inputs ------------------------------------------------------------------------------------

func TestHomeInputs_OpensBeyondTheBoundAreDroppedAndASweepIsRequested(t *testing.T) {
	e := newHPEnv(t, withoutBudget())
	for i := 0; i <= homeInputCap; i++ {
		e.pub.OpenedBy(fmt.Sprintf("UO%d", i), "", hpInstall, e.clock.at())
	}
	claims := e.store.count("ClaimSlackHomeRecheck")
	e.drain()
	if e.store.count("ClaimSlackHomeRecheck") != claims+1 {
		t.Error("an overflow must request a repair sweep")
	}
	if len(e.slack.empties("UO0")) != 1 {
		t.Error("the first open was not served")
	}
	if len(e.slack.empties(fmt.Sprintf("UO%d", homeInputCap))) != 0 {
		t.Error("the open beyond the bound was served")
	}
}

func TestHomeInputs_HookIdsAreDeduplicatedAndBounded(t *testing.T) {
	e := newHPEnv(t, withoutBudget())
	e.open("U1", "")
	e.drain()
	e.store.unlink("U1")
	reads := e.store.count("GetSlackHomeView")
	for i := 0; i < 5; i++ {
		e.pub.LinkChanged([]string{"U1"}, uuid.Nil)
	}
	e.drain()
	if got := e.store.count("GetSlackHomeView") - reads; got != 1 {
		t.Errorf("five hooks for one id rechecked it %d times", got)
	}

	ids := make([]string, homeInputCap+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("UH%d", i)
	}
	claims := e.store.count("ClaimSlackHomeRecheck")
	e.pub.LinkChanged(ids, uuid.Nil)
	e.drain()
	if e.store.count("ClaimSlackHomeRecheck") != claims+1 {
		t.Error("a hook overflow must request a repair sweep")
	}
}

// ---- the loop ----------------------------------------------------------------------------------

type hpTimers struct {
	mu sync.Mutex
	ds []time.Duration
}

func (h *hpTimers) newTimer(d time.Duration) (<-chan time.Time, func()) {
	h.mu.Lock()
	h.ds = append(h.ds, d)
	h.mu.Unlock()
	return make(chan time.Time), func() {}
}

func (h *hpTimers) last() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ds) == 0 {
		return 0
	}
	return h.ds[len(h.ds)-1]
}

func TestHomeRun_StartupPassThenWakesOnInputs(t *testing.T) {
	e := newHPEnv(t, withoutStartup())
	timers := &hpTimers{}
	e.cfg.NewTimer = timers.newTimer
	e.restart()
	done := make(chan struct{})
	go func() { e.pub.Run(e.ctx); close(done) }()

	eventually(t, "the startup pass", func() bool { return e.store.count("ClaimSlackHomeRecheck") == 1 })
	eventually(t, "the periodic timer", func() bool { return timers.last() == homeSweepInterval })

	e.open("U1", "")
	eventually(t, "the open to be published", func() bool { return len(e.slack.populated("U1")) == 1 })
	e.revoke("U1", hpA)
	eventually(t, "the hook clear", func() bool { return e.slack.kind(hpInstall, "U1") == "link" })

	e.cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

func TestHomePanic_ContainedPerJobAndTheLoopCarriesOn(t *testing.T) { // R24
	e := newHPEnv(t)
	e.src.panicFor[hpA] = true
	e.open("U1", "")
	e.open("U2", "")
	e.drain()
	if e.view("U2") != "view" {
		t.Error("a panicking job stopped the next one")
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "job panicked") {
		t.Error("the panic was not logged")
	}
	if strings.Contains(logs, "U1") || strings.Contains(logs, hpA.String()) {
		t.Errorf("the panic log carries an identifier:\n%s", logs)
	}

	e.src.mu.Lock()
	e.src.panicFor[hpA] = false
	e.src.mu.Unlock()
	e.advance(homeSpacing)
	e.open("U1", "")
	e.drain()
	if e.view("U1") != "view" {
		t.Error("the loop did not recover")
	}
}

func TestHomePanic_RunSurvivesAPanickingJob(t *testing.T) { // R24
	e := newHPEnv(t, withoutStartup())
	e.src.panicFor[hpA] = true
	e.restart()
	done := make(chan struct{})
	go func() { e.pub.Run(e.ctx); close(done) }()
	e.open("U1", "")
	e.open("U2", "")
	eventually(t, "the second open to be published", func() bool { return len(e.slack.populated("U2")) == 1 })
	e.cancel()
	<-done
}

func TestHomeLogs_CarryNoIdentifiersAndRedactErrors(t *testing.T) {
	e := newHPEnv(t)
	secret := "xoxb-" + "hometest" + "redactme0123456789"
	e.open("U1", "")
	e.drain()
	e.store.errs["GetSlackHomeView"] = errors.New("ledger down " + secret)
	e.revoke("U1", hpA)
	e.drain()
	e.src.err = errors.New("home down " + secret)
	e.advance(homeSpacing)
	e.open("U2", "")
	e.drain()

	logs := e.logs.String()
	if !strings.Contains(logs, "ledger down") || !strings.Contains(logs, "home down") {
		t.Fatalf("the failures were not logged:\n%s", logs)
	}
	for _, banned := range []string{secret, "U1", "U2", hpA.String(), hpB.String(), "Task 1 title", "Task 2 title"} {
		if strings.Contains(logs, banned) {
			t.Errorf("the log carries %q:\n%s", banned, logs)
		}
	}
	if got := strings.Count(logs, "home installation"); got != 1 {
		t.Errorf("the installation key must be logged once when it changes, got %d lines", got)
	}
}

// ---- no bot token configured (the default state of a fresh install) ------------------------------

// hpTokenAPI is the fake workspace behind the PRODUCTION poster's token read: InstallClient fails
// the way slackPoster.InstallClient does while no bot token is set, and the fake Slack answers once
// there is one.
type hpTokenAPI struct {
	*hpSlack
	poster *slackPoster
}

var _ homeAPI = (*hpTokenAPI)(nil)

func (a *hpTokenAPI) InstallClient(ctx context.Context) (*homeClient, string, error) {
	if _, err := a.poster.token(ctx); err != nil {
		return nil, "", err
	}
	return a.hpSlack.InstallClient(ctx)
}

// warnLines is the Warn records of a log buffer.
func warnLines(logs string) []string {
	var out []string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "level=WARN") {
			out = append(out, l)
		}
	}
	return out
}

func TestHomePoster_AnUnsetBotTokenIsTheExportedSentinel(t *testing.T) {
	ctx := context.Background()
	p := NewPoster(func(context.Context) (string, error) { return "", nil }, nil, NewSlackBudget())
	if _, _, err := p.(homeAPI).InstallClient(ctx); !errors.Is(err, ErrSlackBotTokenNotConfigured) {
		t.Errorf("InstallClient with no token: err = %v, want ErrSlackBotTokenNotConfigured", err)
	}
	if _, err := p.Post(ctx, "C1", "", "x"); !errors.Is(err, ErrSlackBotTokenNotConfigured) {
		t.Errorf("Post with no token: err = %v, want ErrSlackBotTokenNotConfigured", err)
	}

	boom := errors.New("hp: settings read failed")
	p = NewPoster(func(context.Context) (string, error) { return "", boom }, nil, NewSlackBudget())
	_, _, err := p.(homeAPI).InstallClient(ctx)
	if !errors.Is(err, boom) || errors.Is(err, ErrSlackBotTokenNotConfigured) {
		t.Errorf("a failing token read: err = %v, want that error and not the sentinel", err)
	}
}

// With no bot token every pass, clear and open of the publisher fails at the installation bind. That
// is not a fault, so it logs no Warn, wakes once per homeSweepInterval instead of backing off (5 s,
// doubling, 60 s, which is a Warn a minute for good), drops an open (opens arrive only over the
// socket, which needs a token) and keeps the revocation work for the day a token appears. Nothing
// here looks at slack_enabled: a clear is still owed when Slack is off but a token is set.
func TestHomeNoBotToken_StaysQuietForAnHourAndKeepsTheRevocationWork(t *testing.T) {
	e := newHPEnv(t)
	e.open("U2", "")
	e.open("U3", "")
	e.drain()
	if e.view("U2") != "view" || e.view("U3") != "view" {
		t.Fatalf("setup: Slack shows %q for U2 and %q for U3", e.view("U2"), e.view("U3"))
	}
	calls, claims := len(e.slack.calls()), e.store.count("ClaimSlackHomeRecheck")

	// The process now runs with no bot token (a restart on an install whose token was removed).
	var mu sync.Mutex
	token := ""
	poster := NewPoster(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return token, nil
	}, nil, e.budget).(*slackPoster)
	pub, err := newHomePublisher(e.cfg, &hpTokenAPI{hpSlack: e.slack, poster: poster})
	if err != nil {
		t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = pub

	// Two links ended while there was no token: U2's is named by its hook clear alone, U3's only by
	// its owner key (which rechecks every populated row of that owner).
	e.store.unlink("U2")
	e.store.unlink("U3")
	e.pub.LinkChanged([]string{"U2"}, uuid.Nil)
	e.pub.LinkChanged(nil, hpC)
	e.open("U1", "") // dropped: there is no token to publish with

	wakes := e.runWakes(time.Hour)
	if wakes > 13 {
		t.Errorf("%d wakes in an hour with no bot token, want about one per %v", wakes, homeSweepInterval)
	}
	if warns := warnLines(e.logs.String()); len(warns) != 0 {
		t.Errorf("%d Warn records in an hour with no bot token, want none; the first: %s", len(warns), warns[0])
	}
	if got := len(e.slack.calls()); got != calls {
		t.Errorf("%d views.publish calls were made with no bot token", got-calls)
	}
	if got := e.store.count("ClaimSlackHomeRecheck"); got != claims {
		t.Errorf("%d repair passes ran with no bot token", got-claims)
	}
	if e.view("U2") != "view" || e.view("U3") != "view" {
		t.Fatalf("Slack shows %q for U2 and %q for U3: nothing could have been sent without a token", e.view("U2"), e.view("U3"))
	}

	// The token appears: the queued hook clear and owner key (not lost, not given up on) run within
	// one interval.
	mu.Lock()
	token = "tok"
	mu.Unlock()
	e.store.errs["ClaimSlackHomeRecheck"] = errHPDB // the repair sweep must not be what clears them
	e.run(homeSweepInterval + time.Second)
	for _, id := range []string{"U2", "U3"} {
		if e.view(id) != "link" {
			t.Errorf("%s's revoked Home shows %q once the token appeared, want the link prompt", id, e.view(id))
		}
		if r := e.mustRow(id); r.hasRunData {
			t.Errorf("%s's ledger row still says run data may be shown: %+v", id, r)
		}
	}
	if got := len(e.slack.populated("U1")); got != 0 {
		t.Errorf("the open dropped while there was no token was served later: %d populated views", got)
	}
}

// The same wait with NOTHING queued: no hook clear and no owner key, so no job reaches the
// installation bind ahead of the repair pass, and the pass's own no-token branch is the only thing
// that looks for the token again. It must do so within one homeSweepInterval (mutant: that branch
// waits 24 hours), and the pass it then runs must clear a row whose link ended while there was no
// token, the way a hook clear would.
func TestHomeNoBotToken_NothingQueuedStillRepairsWithinOneIntervalOfTheTokenAppearing(t *testing.T) {
	e := newHPEnv(t)
	e.open("U2", "")
	e.open("U3", "")
	e.drain()
	if e.view("U2") != "view" || e.view("U3") != "view" {
		t.Fatalf("setup: Slack shows %q for U2 and %q for U3", e.view("U2"), e.view("U3"))
	}
	claims := e.store.count("ClaimSlackHomeRecheck")

	// The process now runs with no bot token.
	var mu sync.Mutex
	token := ""
	poster := NewPoster(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return token, nil
	}, nil, e.budget).(*slackPoster)
	pub, err := newHomePublisher(e.cfg, &hpTokenAPI{hpSlack: e.slack, poster: poster})
	if err != nil {
		t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = pub

	// U2's link ended and no hook was told: only a repair pass can find the mismatch.
	e.store.unlink("U2")

	e.run(2 * time.Minute)
	if got := e.store.count("ClaimSlackHomeRecheck"); got != claims {
		t.Errorf("%d repair passes claimed rows with no bot token", got-claims)
	}
	if e.view("U2") != "view" {
		t.Fatalf("Slack shows %q for U2: nothing could have been sent without a token", e.view("U2"))
	}

	// The token appears: the next pass is due within one interval of the failed one, and clears U2.
	mu.Lock()
	token = "tok"
	mu.Unlock()
	e.run(homeSweepInterval + time.Second)
	if got := e.store.count("ClaimSlackHomeRecheck") - claims; got != 1 {
		t.Errorf("%d repair passes within %v of the token appearing, want 1", got, homeSweepInterval+time.Second)
	}
	if e.view("U2") != "link" {
		t.Errorf("U2's revoked Home shows %q once the token appeared, want the link prompt", e.view("U2"))
	}
	if r := e.mustRow("U2"); r.hasRunData {
		t.Errorf("U2's ledger row still says run data may be shown: %+v", r)
	}
	if e.view("U3") != "view" || !e.mustRow("U3").hasRunData {
		t.Errorf("U3 is still linked, but Slack shows %q and its row is %+v", e.view("U3"), e.mustRow("U3"))
	}
}

// An installation error that is not "no token" (a failing settings read, auth.test refusing) is a
// fault: it still warns and backs off 5 s, doubling.
func TestHomeInstallUnavailable_OtherErrorsStillWarnAndBackOff(t *testing.T) {
	e := newHPEnv(t, withoutStartup())
	e.slack.instErr = errHPDB
	e.pub.LinkChanged([]string{"U1"}, uuid.Nil)
	// The clear and the startup pass fail at +0 s and again at +5 s, +15 s and +35 s (5, 10, 20, 40 s).
	if wakes := e.runWakes(time.Minute); wakes != 3 {
		t.Errorf("%d wakes in the first minute of a failing installation, want the 5 s, 10 s, 20 s backoff (3)", wakes)
	}
	if len(warnLines(e.logs.String())) == 0 {
		t.Error("a failing installation logged no Warn")
	}
}

// ---- mutation-proof regressions ----------------------------------------------------------------
//
// Each test below passes on the publisher as written and fails on one named mutant of it; the
// mutants are in the comments.

// gate() spaces the next Home read from the later of the last read and the last populated attempt
// (mutant: spacing from the last read only). The fence statement returns 6 s after the read, so the
// send is stamped 6 s after it: the read spacing alone would let the next read go at +10 s, the
// send's spacing makes it wait until +16 s.
func TestHomeGate_SpacingRunsFromTheLastPopulatedSendNotJustTheLastRead(t *testing.T) {
	e := newHPEnv(t)
	t0 := e.clock.at()
	n := 0
	e.store.afterUpsert = func(string) {
		if n++; n == 1 {
			e.clock.Advance(6 * time.Second)
		}
	}
	e.open("U1", "")
	e.drain()
	pops := e.slack.populated("U1")
	if len(pops) != 1 || !pops[0].at.Equal(t0.Add(6*time.Second)) {
		t.Fatalf("setup: want one populated send at +6 s, got %+v", pops)
	}
	e.open("U1", e.slack.hash("U1")) // at +6 s
	e.drain()
	if got := e.src.readsOf(hpA); got != 1 {
		t.Fatalf("an open 0 s after a send read the Home again: %d reads", got)
	}
	e.advance(4 * time.Second) // +10 s: 10 s after the read, only 4 s after the send
	if got := e.src.readsOf(hpA); got != 1 {
		t.Errorf("the Home was read %d times at +10 s: the spacing must run from the send at +6 s, not only the read", got)
	}
	e.advance(6 * time.Second) // +16 s: 10 s after the send
	if got := e.src.readsOf(hpA); got != 2 {
		t.Errorf("the deferred open did not read at +16 s: %d reads", got)
	}
}

// The publisher's own gates are non-consuming; only the poster spends a token, once per call
// (mutant: the pre-fence gate in run() admits with the consuming Admit instead of Admissible). The
// fake poster spends exactly as the production one does, so the bucket must have lost exactly one
// token per views.publish that reached it.
func TestHomeBudget_ThePublisherSpendsNoTokenOfItsOwn(t *testing.T) {
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	calls := len(e.slack.calls()) // the bootstrap view and the populated view
	if calls != 2 {
		t.Fatalf("setup: %d views.publish calls, want 2: %v", calls, sequence(e.slack.calls()))
	}
	e.budget.mu.Lock()
	got := e.budget.methods[MethodViewsPublish].tokens
	e.budget.mu.Unlock()
	if want := viewsPublishCapacity - float64(calls); got != want {
		t.Errorf("the views.publish bucket holds %v tokens after %d calls, want %v: a publisher gate consumed a token", got, calls, want)
	}
}

// When the handoff's inline clear fails and must retry, the open stays pending behind the clear's
// next attempt, so B's Home is published without another event (mutant: the handoff finishes the
// open instead of deferring it to the clear's retryAt).
func TestHomeHandoff_FailedInlineClearKeepsTheOpenPendingBehindItsRetry(t *testing.T) {
	e, t0, _ := handoffEnv(t, 0)
	e.slack.once(func(c hpCall) bool { return isEmpty(c) && c.at.After(t0) }, actErrLost) // B's inline clear is lost
	e.run(2 * time.Minute)
	if got := len(e.slack.populated("U1")); got != 2 {
		t.Fatalf("B's open never finished after its inline clear failed: %v", sequence(e.slack.calls()))
	}
	if got := e.slack.viewFP(hpInstall, "U1"); got != hpFP(hpData(2)) {
		t.Errorf("Slack does not show B's Home: %q", e.view("U1"))
	}
}

// An ambiguous failure of a clear forgets the hash and the fingerprint, exactly as an ambiguous
// failure of a populated publish does (mutant: sendClear's failure branch keeps the cache). The clear
// (the link prompt, after a deactivation) may have been applied, so after the same link (same
// generation) is back, a hashless open must publish the Home again instead of trusting the
// fingerprint of a view Slack may no longer show.
func TestHomeClear_AmbiguousFailureForgetsTheFingerprint(t *testing.T) {
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain()
	if e.view("U1") != "view" {
		t.Fatalf("setup: Slack shows %q", e.view("U1"))
	}
	e.slack.once(isEmpty, actErrApplied) // the link prompt is applied, but the call reports an error
	e.revoke("U1", hpA)
	e.drain()
	if e.view("U1") != "link" {
		t.Fatalf("setup: Slack shows %q after the ambiguous clear, want the link prompt", e.view("U1"))
	}
	e.store.link("U1", hpA, "gA") // the same link (same generation) is back
	e.advance(homeSpacing)
	e.open("U1", "") // an open with no view key
	e.run(30 * time.Second)
	if e.view("U1") != "view" {
		t.Errorf("Slack shows %q: the fingerprint survived an ambiguous clear and the Home was never republished", e.view("U1"))
	}
}

// A populated row is "owned by the current link" only when BOTH the user and the link generation
// match; either one differing sends the neutral view (mutants: the recheck compares the user only,
// or the generation only).
func TestHomeRecheck_ABindingThatDiffersInUserOrGenerationIsCleared(t *testing.T) {
	for _, tc := range []struct {
		name string
		user uuid.UUID
		gen  string
	}{
		{"same user, new link generation", hpA, "gA2"},
		{"other user, same generation string", hpB, "gA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHPEnv(t)
			e.open("U1", "")
			e.drain()
			if e.view("U1") != "view" {
				t.Fatalf("setup: Slack shows %q", e.view("U1"))
			}
			e.store.link("U1", tc.user, tc.gen)
			e.pub.LinkChanged([]string{"U1"}, hpA)
			e.drain()
			if e.view("U1") != "blank" {
				t.Errorf("Slack shows %q, want the neutral view for a row the current link does not own", e.view("U1"))
			}
			if r := e.mustRow("U1"); r.hasRunData {
				t.Errorf("the row still says run data may be shown: %+v", r)
			}
		})
	}
}

// pickHash prefers the remembered hash over an event hash that arrived no later than it (mutant: the
// event hash always wins). The only reachable tie is an event arriving at the very instant of our
// acknowledgement (hashAt and ackAt are always set together, so any later arrival is after both and
// any earlier one is discarded): on a tie our own hash wins, and the publish does not hit a
// hash_conflict.
func TestHomeHash_EventHashArrivingAtTheInstantOfOurAckLosesToOurHash(t *testing.T) {
	e := newHPEnv(t)
	e.open("U1", "")
	e.drain() // cold open: the bootstrap view and the populated view, acknowledged at t0
	e.src.set(hpA, hpData(9))
	e.open("U1", "hash-of-a-view-we-never-put-there") // arrives at t0 exactly: a tie with our acknowledgement
	e.run(30 * time.Second)
	pops := e.slack.populated("U1")
	if len(pops) != 2 {
		t.Fatalf("want the cold publish and the republish, got %v", sequence(e.slack.calls()))
	}
	if pops[1].reqHash != pops[0].newHash || pops[1].outcome != "applied" {
		t.Errorf("the republish used hash %q (outcome %s), want our own acknowledged hash %q", pops[1].reqHash, pops[1].outcome, pops[0].newHash)
	}
}

// Transient failures of the handoff's inline clear do not use up the open's handoff rounds: the
// open stays pending behind the clear's backoff, so after more failed clears than there are rounds
// B's Home is still published once the clear succeeds, with no further open event (mutant: the
// round is counted before the clear's outcome is known).
func TestHomeHandoff_TransientClearFailuresDoNotExhaustTheRounds(t *testing.T) {
	e, t0, _ := handoffEnv(t, 0)
	e.slack.rule(func(c hpCall) bool { return isEmpty(c) && c.at.After(t0) }, actErrLost, 6, 0)
	e.run(10 * time.Minute)
	if got := len(e.slack.populated("U1")); got != 2 {
		t.Fatalf("B's open never finished after %d transient clear failures: %v", homeHandoffRounds+1, sequence(e.slack.calls()))
	}
	if got := e.slack.viewFP(hpInstall, "U1"); got != hpFP(hpData(2)) {
		t.Errorf("Slack does not show B's Home: %q", e.view("U1"))
	}
}
