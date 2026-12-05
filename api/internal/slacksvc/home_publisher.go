package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The App Home publisher (PRD #4848, plan section 5 "homePublisher protocol and failure model").
//
// ONE goroutine (Run) runs every Home views.publish, every ledger write and every Home read. The
// api is a hard singleton (replicaCount 1, Recreate), so "one goroutine" is "one writer": the
// protocol below needs no lock around the fence-and-send, and takes none. Everything the rest of
// the process hands in (OpenedBy, LinkChanged) is a non-blocking enqueue.
//
// The invariant the protocol maintains (plan section 5): if Slack may display run data for a Slack
// id under an installation, the ledger row (slack_home_views) for that pair says so. A populated
// send is made only after the fence (UpsertSlackHomeViewPopulated) returned: the final read of the
// confirmed active link and the durable ledger write in ONE statement. A revocation that commits
// before the fence's snapshot sends nothing; one that commits after can leave at most that one
// send, and its hook clear is the next views.publish job. A clear is a recheck request: it re-reads
// the ledger row and the current link immediately before any empty view, so a clear built from
// stale state sends nothing when the current link owns the row. The tests in
// home_publisher_test.go run these paths against a fake store that models the SQL.
//
// Change-triggered publishes plug in beside the opens without reshaping them (home_changes.go): a
// change refresh is a homeOpenJob whose kind is homeRefreshChange (Telemetry priority, no event
// hash) taken after every clear, open and repair pass; MarkRun and AnchorMoved are inputs beside
// OpenedBy and LinkChanged, and the viewer index (home_viewers.go) says whose Home is on display.
// Thread permalinks (home_permalinks.go) are the threadLinks argument of homeBlocks, computed after
// the Home read and before the fence, and a separate fill job asks Slack for the ones that are
// missing.

const (
	// homeInputCap bounds every input set (opens, hook ids, hook owners). An overflow drops the
	// entry and requests a repair sweep instead of growing.
	homeInputCap = 4096
	// homeStateCap bounds the per-Slack-id state. Evicting a live entry only allows an earlier
	// attempt (it forgets spacing and hashes).
	homeStateCap = 4096
	// homeSpacing is the per-Slack-id spacing between populated attempts, between Home reads and
	// between courtesy views.
	homeSpacing = 10 * time.Second
	// homeSweepInterval is the periodic re-check of the ledger (also run once at start).
	homeSweepInterval = 5 * time.Minute
	// homeBackoffMin and homeBackoffMax bound the read-error backoff: 5 s, doubling, 60 s.
	homeBackoffMin = 5 * time.Second
	homeBackoffMax = time.Minute
	// homeSendMargin is added to the Slack HTTP timeout to get the send window the fence records
	// (SendWindowSeconds, the ledger's latest_send_at).
	homeSendMargin = 5 * time.Second
	// homeBootstrapRetries is how many times a hashless bootstrap acknowledgement is retried (after
	// spacing) before the open waits for its next trigger.
	homeBootstrapRetries = 3
	// homeHandoffRounds bounds the relink handoff per open: one round is an inline clear and, when
	// it went out inside the previous owner's send window, a wait for that window to close.
	homeHandoffRounds = 2
	// homeOwnerListCap is ListSlackHomeViewsForOwner's LIMIT; a full page also requests a sweep.
	homeOwnerListCap = 50
	// homeDBTimeout is the context deadline of every store call and Home read.
	homeDBTimeout = 30 * time.Second
	// homeMaxReruns bounds the re-runs of one open inside one execution: one conflict re-run plus
	// the handoff rounds, with headroom.
	homeMaxReruns = homeHandoffRounds + 4
	// homeDefaultTimeout is the Slack HTTP timeout assumed when the config carries none (the
	// SLACK_HTTP_TIMEOUT default).
	homeDefaultTimeout = 15 * time.Second
	// homeWarnEvery throttles repeated warnings of the same kind.
	homeWarnEvery = time.Minute
)

// HomeStore is the slice of the store the publisher uses: the ledger (slack_home_views) and the
// confirmed-link resolution it is fenced against. *store.Queries implements it; tests use a fake.
type HomeStore interface {
	ResolveSlackHomeLink(ctx context.Context, slackUserID string) (store.ResolveSlackHomeLinkRow, error)
	GetSlackHomeView(ctx context.Context, arg store.GetSlackHomeViewParams) (store.GetSlackHomeViewRow, error)
	UpsertSlackHomeViewPopulated(ctx context.Context, arg store.UpsertSlackHomeViewPopulatedParams) (int64, error)
	ResolveSlackHomePublish(ctx context.Context, arg store.ResolveSlackHomePublishParams) (int64, error)
	MarkSlackHomeViewCleared(ctx context.Context, arg store.MarkSlackHomeViewClearedParams) (bool, error)
	RecordSlackHomeClearFailed(ctx context.Context, arg store.RecordSlackHomeClearFailedParams) error
	ListSlackHomeViewsForOwner(ctx context.Context, arg store.ListSlackHomeViewsForOwnerParams) ([]store.SlackHomeView, error)
	ClaimSlackHomeRecheck(ctx context.Context, arg store.ClaimSlackHomeRecheckParams) ([]store.ClaimSlackHomeRecheckRow, error)
	// GetRunOwnerForSlackHome resolves a change mark (a run id) to the run's owner and kind;
	// pgx.ErrNoRows = the run is gone.
	GetRunOwnerForSlackHome(ctx context.Context, id uuid.UUID) (store.GetRunOwnerForSlackHomeRow, error)
	// ListSlackHomeAnchors is the owner's live DM anchors of the given runs, for the thread links.
	ListSlackHomeAnchors(ctx context.Context, arg store.ListSlackHomeAnchorsParams) ([]store.ListSlackHomeAnchorsRow, error)
}

var _ HomeStore = (*store.Queries)(nil)

// HomePublisherConfig is what NewHomePublisher needs.
type HomePublisherConfig struct {
	// Store is the ledger and link store (*store.Queries).
	Store HomeStore
	// Source reads one owner's Home data.
	Source HomeSource
	// Poster is the production poster (slacksvc.NewPoster's result). The Home calls live on the
	// production poster only, not on the Poster interface, so the constructor asserts them; a
	// poster without them is a construction error.
	Poster Poster
	// Budget is the admission budget the Poster was built with. The publisher reads it
	// non-consumingly (Admissible, NextAdmit); the Poster consumes it at each HTTP call.
	Budget *SlackBudget
	// BaseURL supplies the public base URL for the links in the view (settings.PublicBaseURL).
	BaseURL func(context.Context) (string, error)
	// Verifier resolves an owner's verified DM (*DeliveryVerifier), which the thread links are
	// checked against. Nil leaves the Home on web links only.
	Verifier HomeVerifier
	// HTTPTimeout is SlackHTTPTimeout: it bounds one send, and with homeSendMargin it is the send
	// window the fence records. Zero means 15 s.
	HTTPTimeout time.Duration
	// ResetDelivery, when set, is called when the installation changes (DeliveryVerifier.Reset), so
	// a DM channel resolved under the old installation is never reused.
	ResetDelivery func()
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// Now is the clock (default time.Now). Every wake, spacing and deadline is computed from it.
	Now func() time.Time
	// NewTimer arms the wake timer Run sleeps on (default time.NewTimer). It returns the channel
	// and a stop function.
	NewTimer func(d time.Duration) (<-chan time.Time, func())
}

// NewHomePublisher builds the publisher over the production poster. cfg.Poster must be the value
// NewPoster returned: the constructor asserts the Home calls (installation client, views.publish,
// chat.getPermalink) on it, because homeAPI mentions an unexported client type and so cannot be
// implemented outside this package; accepting the exported Poster and asserting keeps main.go's
// call site as simple as every other consumer of the one poster value.
func NewHomePublisher(cfg HomePublisherConfig) (*HomePublisher, error) {
	api, ok := cfg.Poster.(homeAPI)
	if !ok {
		return nil, errors.New("slacksvc: home publisher: the poster does not provide the App Home calls")
	}
	return newHomePublisher(cfg, api)
}

func newHomePublisher(cfg HomePublisherConfig, api homeAPI) (*HomePublisher, error) {
	if cfg.Store == nil {
		return nil, errors.New("slacksvc: home publisher: no store")
	}
	if cfg.Source == nil {
		return nil, errors.New("slacksvc: home publisher: no home source")
	}
	if api == nil {
		return nil, errors.New("slacksvc: home publisher: no poster")
	}
	p := &HomePublisher{
		store: cfg.Store, source: cfg.Source, api: api, budget: cfg.Budget,
		baseURL: cfg.BaseURL, timeout: cfg.HTTPTimeout, resetDelivery: cfg.ResetDelivery,
		verifier: cfg.Verifier,
		log:      cfg.Logger, now: cfg.Now, newTimer: cfg.NewTimer,
		opens:      newHomeQueue[homeOpenKey, *homeOpenJob](),
		hookIDs:    newHomeQueue[string, *homeClear](),
		hookOwners: newHomeQueue[uuid.UUID, *homeOwnerJob](),
		marks:      newHomeQueue[uuid.UUID, uuid.UUID](),
		recheck:    newHomeQueue[string, *homeClear](),
		changes:    newHomeQueue[homeOpenKey, *homeOpenJob](),
		fills:      newHomeQueue[homeOpenKey, *homeFill](),
		viewers:    newHomeViewers(),
		pm:         newHomePermalinks(),
		wake:       make(chan struct{}, 1),
		slack:      map[string]*homeSlack{},
		warned:     map[string]time.Time{},
	}
	if p.timeout <= 0 {
		p.timeout = homeDefaultTimeout
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.newTimer == nil {
		p.newTimer = realHomeTimer
	}
	return p, nil
}

func realHomeTimer(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

// HomePublisher publishes the App Home view and keeps the ledger honest. It implements
// HomeOpenedHandler (OpenedBy) and the link-change hook (LinkChanged). Run drives it.
type HomePublisher struct {
	store         HomeStore
	source        HomeSource
	api           homeAPI
	budget        *SlackBudget
	baseURL       func(context.Context) (string, error)
	timeout       time.Duration
	resetDelivery func()
	verifier      HomeVerifier
	log           *slog.Logger
	now           func() time.Time
	newTimer      func(d time.Duration) (<-chan time.Time, func())

	// Inputs, written by other goroutines and drained by Run; guarded by mu. wake carries one
	// token so Run notices a new input without polling. marks are the run ids MarkRun recorded
	// (the value repeats the key: the queue hands back values).
	mu         sync.Mutex
	opens      *homeQueue[homeOpenKey, *homeOpenJob]
	hookIDs    *homeQueue[string, *homeClear]
	hookOwners *homeQueue[uuid.UUID, *homeOwnerJob]
	marks      *homeQueue[uuid.UUID, uuid.UUID]
	sweepReq   bool
	inputDrops int
	markDrops  int
	wake       chan struct{}

	// pm is the permalink cache and the per-run epochs: the one other piece AnchorMoved writes, with
	// a lock of its own.
	pm *homePermalinks

	// Run's own state: never touched by another goroutine.
	install     string
	recheck     *homeQueue[string, *homeClear]
	changes     *homeQueue[homeOpenKey, *homeOpenJob] // one pending change per (install, Slack id)
	fills       *homeQueue[homeOpenKey, *homeFill]    // one pending permalink fill per (install, Slack id)
	viewers     *homeViewers
	changeDrops int
	slack       map[string]*homeSlack
	tick        uint64
	sweep       *homeSweep
	sweepFails  int
	// loggedMarkDrops is the markDrops total already reported.
	loggedMarkDrops int
	sweepRetryAt    time.Time
	nextSweepAt     time.Time
	lastWasPass     bool
	originDrops     int
	warned          map[string]time.Time
	loggedInstall   bool
}

// ---- inputs --------------------------------------------------------------------------------

// homeOpenKey identifies an open: the installation the event was delivered for and the Slack user.
type homeOpenKey struct{ origin, slack string }

// homeRefreshKind is what triggered a refresh; it picks the budget priority.
type homeRefreshKind uint8

const (
	// homeRefreshOpen is an app_home_opened event.
	homeRefreshOpen homeRefreshKind = iota
	// homeRefreshChange is a change mark on one of the viewer's runs (home_changes.go).
	homeRefreshChange
)

func (k homeRefreshKind) priority() Priority {
	switch k {
	case homeRefreshChange:
		return PriorityTelemetry
	default:
		return PriorityStatus
	}
}

// homeOpenJob is a pending refresh for one Slack user. Its progress fields survive a deferral, so a
// job that waits for a wake resumes with its round and retry counts.
type homeOpenJob struct {
	kind      homeRefreshKind
	origin    string
	slack     string
	hash      string // the event's view hash ("" when it carried none)
	arrivedAt time.Time
	readyAt   time.Time

	// owner and gen are what a change job was queued for: the viewer-index entry's owner and link
	// generation. The refresh publishes only while the Slack id's current link is exactly this pair.
	// Unused by an open, which takes whatever link the Slack id has.
	owner uuid.UUID
	gen   string

	round      int  // handoff rounds used
	bootstraps int  // hashless bootstrap attempts made
	conflicts  int  // hash_conflict re-runs used
	fails      int  // consecutive read errors, for the backoff
	preClear   bool // at the next run, clear before resolving (the handoff's second clear)
	exempt     bool // the conflict re-run: exempt from spacing
}

// homeClear is a pending Clear(S) request. hook clears (a link change, the handoff, an open with
// no link) keep the PRD order: a 429 wakes them at notBefore and any other failure at the
// read-error backoff. Re-check clears (a repair pass found the mismatch) make one try per pass.
type homeClear struct {
	slack   string
	hook    bool
	readyAt time.Time
	fails   int
}

// homeOwnerJob rechecks every populated row of one owner.
type homeOwnerJob struct {
	owner   uuid.UUID
	readyAt time.Time
	fails   int
}

// OpenedBy records that slackUserID opened the Home tab. It only enqueues: opens are keyed by
// (origin, Slack user), the newest kept, at most homeInputCap of them; an open beyond the bound is
// dropped and a repair sweep requested.
func (p *HomePublisher) OpenedBy(slackUserID, viewHash, origin string, arrivedAt time.Time) {
	if slackUserID == "" {
		return
	}
	if arrivedAt.IsZero() {
		arrivedAt = p.now()
	}
	o := &homeOpenJob{kind: homeRefreshOpen, origin: origin, slack: slackUserID, hash: viewHash, arrivedAt: arrivedAt}
	p.mu.Lock()
	p.putOpenLocked(o)
	p.mu.Unlock()
	p.signal()
}

// putOpenLocked queues o, replacing an open of the same key (the newest wins, with fresh progress:
// a new event is a new trigger). A full queue drops a new key and requests a sweep.
func (p *HomePublisher) putOpenLocked(o *homeOpenJob) {
	k := homeOpenKey{origin: o.origin, slack: o.slack}
	if _, ok := p.opens.get(k); !ok && p.opens.size() >= homeInputCap {
		p.sweepReq = true
		p.inputDrops++
		return
	}
	p.opens.set(k, o)
}

// LinkChanged is the link-change hook (Linker.SetOnLinkChanged, Handler.SetSlackLinkChangedHook):
// the link between slackIDs and owner changed, so what the Home shows for them must be re-checked.
// It only enqueues, de-duplicated, in sets of homeInputCap each (an overflow requests a sweep).
// owner is uuid.Nil when the writer could not name one; the owner key rechecks every populated row
// of that owner, so a stale id in slackIDs cannot hide the row that matters.
func (p *HomePublisher) LinkChanged(slackIDs []string, owner uuid.UUID) {
	p.mu.Lock()
	for _, id := range slackIDs {
		if id != "" {
			p.putHookClearLocked(id, time.Time{}, 0)
		}
	}
	if owner != uuid.Nil {
		if _, ok := p.hookOwners.get(owner); !ok {
			if p.hookOwners.size() >= homeInputCap {
				p.sweepReq = true
				p.inputDrops++
			} else {
				p.hookOwners.put(owner, &homeOwnerJob{owner: owner})
			}
		}
	}
	p.mu.Unlock()
	p.signal()
}

// putHookClearLocked queues a hook Clear(S) unless one is already queued (the earlier readyAt
// stands: a fresh trigger must not bypass a pending wake).
func (p *HomePublisher) putHookClearLocked(slackID string, readyAt time.Time, fails int) {
	if _, ok := p.hookIDs.get(slackID); ok {
		return
	}
	if p.hookIDs.size() >= homeInputCap {
		p.sweepReq = true
		p.inputDrops++
		return
	}
	p.hookIDs.put(slackID, &homeClear{slack: slackID, hook: true, readyAt: readyAt, fails: fails})
}

func (p *HomePublisher) putHookClear(slackID string, readyAt time.Time, fails int) {
	p.mu.Lock()
	p.putHookClearLocked(slackID, readyAt, fails)
	p.mu.Unlock()
}

func (p *HomePublisher) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// ---- the loop ------------------------------------------------------------------------------

// Run is the one goroutine: the startup pass, a pass every five minutes, the clear and open
// queues, and the wakes jobs ask for. It returns when ctx is done.
func (p *HomePublisher) Run(ctx context.Context) {
	for {
		p.drain(ctx)
		if ctx.Err() != nil {
			return
		}
		var fire <-chan time.Time
		stop := func() {}
		if at, ok := p.nextWake(); ok {
			fire, stop = p.newTimer(max(at.Sub(p.now()), time.Millisecond))
		}
		select {
		case <-ctx.Done():
			stop()
			return
		case <-p.wake:
		case <-fire:
		}
		stop()
	}
}

// drain runs ready jobs, highest priority first, until none is ready.
func (p *HomePublisher) drain(ctx context.Context) {
	for ctx.Err() == nil && p.step(ctx) {
	}
}

// step runs the highest-priority ready job and reports whether there was one.
//
// Order: hook clears (ids, then owners), re-check clears, then a due repair pass and an open,
// alternating (lastWasPass: an open has not had its turn since the last pass), so a stream of opens
// cannot starve the sweep and a sweep cannot starve opens; then the change class: a pending mark
// (resolved into its coalesced change job, so a burst becomes one publish), a change job, and last a
// permalink fill. A clear therefore always starts ahead of every open, and behind only the hook
// clears already queued ("link-change empty views > opens > change-triggered publishes"); a fill
// makes one Slack call per step, so a clear queued meanwhile runs before the next call.
func (p *HomePublisher) step(ctx context.Context) bool {
	now := p.now()
	p.mu.Lock()
	hc, _ := p.hookIDs.takeFirst(func(c *homeClear) bool { return !c.readyAt.After(now) })
	var oj *homeOwnerJob
	if hc == nil {
		oj, _ = p.hookOwners.takeFirst(func(j *homeOwnerJob) bool { return !j.readyAt.After(now) })
	}
	p.mu.Unlock()
	switch {
	case hc != nil:
		p.guard("clear", func() { p.runClear(ctx, hc) })
		return true
	case oj != nil:
		p.guard("owner", func() { p.runOwner(ctx, oj) })
		return true
	}
	if rc, ok := p.recheck.takeFirst(func(c *homeClear) bool { return !c.readyAt.After(now) }); ok {
		p.guard("clear", func() { p.runClear(ctx, rc) })
		return true
	}
	passDue := p.passDue(now)
	if passDue && !p.lastWasPass {
		p.runPassJob(ctx)
		return true
	}
	p.mu.Lock()
	o, _ := p.opens.takeFirst(func(o *homeOpenJob) bool { return !o.readyAt.After(now) })
	p.mu.Unlock()
	if o != nil {
		p.lastWasPass = false
		p.guard("open", func() { p.runOpen(ctx, o) })
		return true
	}
	if passDue {
		p.runPassJob(ctx)
		return true
	}
	if runID, ok := p.takeMark(); ok {
		p.guard("mark", func() { p.resolveMark(ctx, runID) })
		return true
	}
	if j := p.takeChange(now); j != nil {
		p.guard("change", func() { p.runChange(ctx, j) })
		return true
	}
	if f := p.takeFill(now); f != nil {
		p.guard("fill", func() { p.runFill(ctx, f) })
		return true
	}
	return false
}

// nextWake is when Run should next wake with no new input: the earliest pending job, or the next
// periodic pass. false when nothing is pending.
func (p *HomePublisher) nextWake() (time.Time, bool) {
	var best time.Time
	have := false
	consider := func(t time.Time) {
		if !have || t.Before(best) {
			best, have = t, true
		}
	}
	p.mu.Lock()
	p.hookIDs.each(func(c *homeClear) { consider(c.readyAt) })
	p.hookOwners.each(func(j *homeOwnerJob) { consider(j.readyAt) })
	p.opens.each(func(o *homeOpenJob) { consider(o.readyAt) })
	sweepReq := p.sweepReq
	p.mu.Unlock()
	p.recheck.each(func(c *homeClear) { consider(c.readyAt) })
	p.changes.each(func(j *homeOpenJob) { consider(j.readyAt) })
	p.fills.each(func(f *homeFill) { consider(f.readyAt) })
	if p.recheck.size() == 0 { // a pass waits for the re-check clears of the previous one
		if p.sweep != nil || sweepReq {
			consider(p.sweepRetryAt)
		} else {
			consider(p.nextSweepAt)
		}
	}
	return best, have
}

// passDue reports whether a repair pass may run now: a sweep is active or requested, or the
// periodic time came, no re-check clear of the previous pass is still pending, and the last pass
// did not just fail (its backoff).
func (p *HomePublisher) passDue(now time.Time) bool {
	if p.recheck.size() > 0 {
		return false
	}
	p.mu.Lock()
	req := p.sweepReq
	p.mu.Unlock()
	if p.sweep != nil || req {
		return !p.sweepRetryAt.After(now)
	}
	return !p.nextSweepAt.After(now)
}

// guard runs one job, containing a panic: the job is dropped (it was already taken off its queue),
// the panic is logged redacted, and the loop carries on. R24: a Home failure never reaches a run.
func (p *HomePublisher) guard(name string, f func()) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("slacksvc: home publisher job panicked", "job", name,
				"panic", Redact(fmt.Sprint(r)), "stack", Redact(string(debug.Stack())))
		}
	}()
	f()
}

// ---- install binding -----------------------------------------------------------------------

// homeBind is one job's installation: the client built from ONE token read and the key that token
// belongs to. Every ledger read and write and every Slack call of the job uses this pair.
type homeBind struct {
	c   *homeClient
	key string
}

func (p *HomePublisher) bind(ctx context.Context) (*homeBind, error) {
	c, key, err := p.api.InstallClient(ctx)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, errors.New("slack home: empty installation key")
	}
	if key != p.install || !p.loggedInstall {
		p.installChanged(key)
	}
	return &homeBind{c: c, key: key}, nil
}

// bindFailed logs a failed bind and reports whether it only means no bot token is configured, the
// default state of a fresh install. That is not a fault: it logs at Debug, and clears, owner keys
// and the pass wait a whole homeSweepInterval instead of backing off (an open is dropped), because
// only someone adding the token changes it. It does not look at slack_enabled: a clear is still
// owed when Slack is disabled but a token is set. Any other bind error is a fault and warns
// (throttled).
func (p *HomePublisher) bindFailed(err error) (noToken bool) {
	if errors.Is(err, ErrSlackBotTokenNotConfigured) {
		p.log.Debug("slacksvc: home installation unavailable: no bot token configured")
		return true
	}
	p.warn("home installation unavailable", err)
	return false
}

// installDeferredUntil reports whether a bind error is a rate-limited install discovery and, if so,
// the instant before which the poster makes no discovery call. The publisher waits that instant out
// (plus a millisecond) without counting a failure or warning.
func installDeferredUntil(err error) (time.Time, bool) {
	var d *homeInstallDeferredError
	if errors.As(err, &d) {
		return d.until, true
	}
	return time.Time{}, false
}

// installDeferredWake is installDeferredUntil for a job: when err is a rate-limited discovery it
// logs at Debug (no warning, no failure) and returns the wake, a millisecond past the deadline.
func (p *HomePublisher) installDeferredWake(err error) (time.Time, bool) {
	until, ok := installDeferredUntil(err)
	if !ok {
		return time.Time{}, false
	}
	p.log.Debug("slacksvc: home installation discovery rate limited", "error", Redact(err.Error()))
	return until.Add(time.Millisecond), true
}

// installChanged resets everything keyed by Slack id (hashes, spacing, fingerprints, the viewer index
// and the permalink cache) and the delivery verifier's DM cache, which are only valid for the
// installation they were filled under. The re-check queue and any running sweep belong to the old
// installation and are dropped; hook queues are install-agnostic and stay. A change or fill job
// queued under the old installation stays queued and is dropped when it runs, before it reads
// anything (its key names the installation it was built for). The key is logged once.
func (p *HomePublisher) installChanged(key string) {
	p.install, p.loggedInstall = key, true
	clear(p.slack)
	p.viewers.clear()
	p.pm.reset()
	p.recheck = newHomeQueue[string, *homeClear]()
	p.sweep = nil
	p.sweepFails = 0
	p.sweepRetryAt = time.Time{}
	p.nextSweepAt = time.Time{} // the new installation gets its own pass at once
	p.log.Info("slacksvc: home installation", "install", key)
	if p.resetDelivery != nil {
		p.resetDelivery()
	}
}

// ---- per-Slack-id state --------------------------------------------------------------------

// homeSlack is what the publisher remembers about one Slack id under the current installation.
type homeSlack struct {
	used uint64

	// hash is the view hash to send with the next populated publish, set at an acknowledged call
	// and deleted by every ambiguous outcome and conflict.
	hash    string
	hashAt  time.Time
	hasHash bool
	// ackAt and ackHash are the time and hash of our latest acknowledged call. They survive an
	// ambiguous outcome: an event hash older than ackAt is stale.
	ackAt   time.Time
	ackHash string

	// fp is the fingerprint of the last view we acknowledged for (fpOwner, fpGen); "" = none.
	fp      string
	fpOwner uuid.UUID
	fpGen   string

	// blankRiskUntil: while now is before it, an unconditional (hashless) empty view we sent with an
	// ambiguous outcome may still be applied late by Slack, over a populated view recorded after it.
	// send then leaves fp empty, so no refresh skips on the fingerprint and every open or change
	// refresh republishes against the acknowledged hash; a late blank surfaces as a hash conflict,
	// which the existing re-run (forget, bootstrap, populated) repairs. Clears stay unconditional
	// on purpose: revocation must never wait on a compare-and-set, and the held hash is exactly
	// what an ambiguous outcome forgets. Best effort: the guard is lost on expiry, on LRU eviction
	// (homeStateCap), on installChanged and on restart, and a repair needs a trigger.
	blankRiskUntil time.Time

	lastRead     time.Time // the last Home read (lastAttemptStart)
	lastSend     time.Time // the last populated attempt, stamped at the call
	lastCourtesy time.Time // the last link view
}

func (s *homeSlack) fpMatches(owner uuid.UUID, gen, fp string) bool {
	return fp != "" && s.fp == fp && s.fpOwner == owner && s.fpGen == gen
}

// state returns the entry of slackID, creating it and evicting the least recently used one when
// the map is full.
func (p *HomePublisher) state(slackID string) *homeSlack {
	p.tick++
	if st, ok := p.slack[slackID]; ok {
		st.used = p.tick
		return st
	}
	if len(p.slack) >= homeStateCap {
		var oldest string
		var min uint64
		first := true
		for id, st := range p.slack {
			if first || st.used < min {
				oldest, min, first = id, st.used, false
			}
		}
		delete(p.slack, oldest)
	}
	st := &homeSlack{used: p.tick}
	p.slack[slackID] = st
	return st
}

// recordAck notes an acknowledged call: its time, and the hash Slack returned (none when it
// acknowledged without one, which also deletes the hash to send next).
func (p *HomePublisher) recordAck(st *homeSlack, hash string) {
	now := p.now()
	st.ackAt, st.ackHash = now, hash
	if hash == "" {
		st.hash, st.hasHash = "", false
		return
	}
	st.hash, st.hashAt, st.hasHash = hash, now, true
}

// forget is the ambiguous-outcome reset: the next populated publish must not trust a hash or a
// fingerprint that may no longer describe what Slack displays.
func forget(st *homeSlack) {
	st.hash, st.hasHash = "", false
	st.fp = ""
}

// homeLateEmptyHorizon is how long after an ambiguous unconditional empty publish the Slack id's
// fingerprint stays unrecorded. By analogy with PRD #4848 decision (w), which holds an ambiguous
// populated request for 24 h; Slack gives no delivery bound for an empty request, so this is best
// effort.
const homeLateEmptyHorizon = 24 * time.Hour

// markBlankRisk extends the late-blank window after an ambiguous empty publish sent at sentAt
// (stamped before the call).
func markBlankRisk(st *homeSlack, sentAt time.Time) {
	if until := sentAt.Add(homeLateEmptyHorizon); until.After(st.blankRiskUntil) {
		st.blankRiskUntil = until
	}
}

// ---- Clear(S) ------------------------------------------------------------------------------

// clearResult is what one Clear(S) did.
type clearResult struct {
	// retryAt, when set, keeps the clear pending with a wake at that time; failed says the wake is
	// a read-error backoff (the caller counts it).
	retryAt time.Time
	failed  bool
	// dropped: nothing was sent and nothing is pending (the recheck found nothing to clear, or a
	// courtesy view was not allowed or failed).
	dropped bool
	// retired: the ledger row no longer shows run data after this clear.
	retired bool
	// windowRemaining is the recheck read's seconds until the row's latest send window closes,
	// on the database clock; zero when the window had passed or there was no row.
	windowRemaining float64
}

// clearSlack is Clear(S): a recheck request against the CURRENT confirmed active link, sent as an
// empty view only when the ledger says Slack may show run data that link does not own.
//
//  1. Compare: read the ledger row and resolve the link. Any error other than "no row" keeps the
//     clear pending at the read-error backoff; an errored read is never read as "absent".
//  2. Populated and owned by the current link: drop. No view is sent.
//  3. Populated and mismatched: send the neutral blank view when S has a current link, the link
//     prompt otherwise, at Decision priority, then record it (MarkSlackHomeViewCleared).
//  4. Not populated: S currently linked: drop (by the invariant Slack shows no run data).
//     Otherwise a best-effort link view: Telemetry priority, no ledger write, spaced per id.
//
// hook clears keep the PRD order on a failed send; re-check clears (hook false) make one attempt
// per pass and are retried by the next pass.
func (p *HomePublisher) clearSlack(ctx context.Context, b *homeBind, slackID string, hook bool, fails int) clearResult {
	row, err := db(ctx, func(c context.Context) (store.GetSlackHomeViewRow, error) {
		return p.store.GetSlackHomeView(c, store.GetSlackHomeViewParams{InstallKey: b.key, SlackUserID: slackID})
	})
	absent := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !absent {
		p.warn("home ledger read failed", err)
		return p.readFailed(fails)
	}
	link, err := db(ctx, func(c context.Context) (store.ResolveSlackHomeLinkRow, error) {
		return p.store.ResolveSlackHomeLink(c, slackID)
	})
	linked := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		p.warn("home link read failed", err)
		return p.readFailed(fails)
	}
	if absent || !row.HasRunData {
		if linked {
			return clearResult{dropped: true}
		}
		return p.courtesy(ctx, b, slackID)
	}
	res := clearResult{windowRemaining: row.WindowRemaining}
	if linked && row.UserID == link.UserID && row.LinkGeneration == link.LinkGeneration {
		res.dropped = true
		return res
	}
	return p.sendClear(ctx, b, slackID, row, linked, hook, fails, res)
}

func (p *HomePublisher) readFailed(fails int) clearResult {
	return clearResult{retryAt: p.now().Add(homeBackoffDelay(fails)), failed: true}
}

// sendClear sends the empty view for a populated, mismatched row and records the outcome.
func (p *HomePublisher) sendClear(ctx context.Context, b *homeBind, slackID string, row store.GetSlackHomeViewRow, linked, hook bool, fails int, res clearResult) clearResult {
	// The Slack id's Home is about to stop showing whoever's run data the viewer index names for it:
	// from here no change publish may target it. Dropped before the call, so a clear that fails
	// ambiguously cannot leave an entry for a view that may already be gone; the next open sets it.
	p.viewers.dropSlack(slackID)
	base := p.base(ctx)
	blocks := homeLinkBlocks(base)
	if linked {
		blocks = homeBlankBlocks(base)
	}
	sentAt := p.now()
	sctx, cancel := context.WithTimeout(WithSlackPriority(ctx, PriorityDecision), p.timeout)
	hash, err := p.api.PublishHomeEmpty(sctx, b.c, slackID, blocks)
	cancel()
	st := p.state(slackID)
	switch {
	case err == nil:
		p.recordAck(st, hash)
		st.fp = ""
		if !linked {
			st.lastCourtesy = p.now()
		}
		retired, merr := db(ctx, func(c context.Context) (bool, error) {
			return p.store.MarkSlackHomeViewCleared(c, store.MarkSlackHomeViewClearedParams{
				ClearReadAt: row.ReadAt, InstallKey: b.key, SlackUserID: slackID, PublishSeq: row.PublishSeq})
		})
		switch {
		case merr == nil:
			res.retired = !retired
		case errors.Is(merr, pgx.ErrNoRows):
			// A newer fence (or a retired row): this clear does not apply to the newer view.
		default:
			// Slack shows the empty view but the ledger does not know: it stays populated, which is
			// the safe side; a hook clear tries again, a pass finds it.
			p.warn("home clear not recorded", merr)
			if hook {
				res.retryAt, res.failed = p.now().Add(homeBackoffDelay(fails)), true
			}
		}
	case errors.Is(err, ErrSlackBudgetDenied):
		// No call was made: not an attempt. Retried at the budget's wake, whatever the kind.
		res.retryAt = p.budgetWake(PriorityDecision)
	default:
		// A 429 (not applied) or any other error (ambiguous): one failed attempt.
		p.recordClearFailed(ctx, b.key, slackID)
		p.warn("home clear failed", err)
		if !errors.Is(err, ErrHomeRateLimited) {
			forget(st)
			markBlankRisk(st, sentAt)
		}
		switch {
		case !hook: // a pass or sweep clear made its single attempt; the next pass retries
		case errors.Is(err, ErrHomeRateLimited):
			res.retryAt = p.budgetWake(PriorityDecision)
		default:
			res.retryAt, res.failed = p.now().Add(homeBackoffDelay(fails)), true
		}
	}
	return res
}

func (p *HomePublisher) recordClearFailed(ctx context.Context, key, slackID string) {
	_, err := db(ctx, func(c context.Context) (struct{}, error) {
		return struct{}{}, p.store.RecordSlackHomeClearFailed(c, store.RecordSlackHomeClearFailedParams{InstallKey: key, SlackUserID: slackID})
	})
	if err != nil {
		p.warn("home clear failure not recorded", err)
	}
}

// courtesy is the best-effort link view for a Slack id that has no current link and no run data to
// clear: Telemetry priority, no ledger write, at most one per homeSpacing per id, and no
// fingerprint skip. A failure is not retried: there is nothing to protect.
func (p *HomePublisher) courtesy(ctx context.Context, b *homeBind, slackID string) clearResult {
	// A Slack id with no current link has no viewer, whether or not the view is sent.
	p.viewers.dropSlack(slackID)
	st := p.state(slackID)
	now := p.now()
	if !st.lastCourtesy.IsZero() && now.Sub(st.lastCourtesy) < homeSpacing {
		return clearResult{dropped: true}
	}
	if !p.budget.Admissible(MethodViewsPublish, PriorityTelemetry) {
		return clearResult{dropped: true}
	}
	st.lastCourtesy = now
	sentAt := p.now()
	sctx, cancel := context.WithTimeout(WithSlackPriority(ctx, PriorityTelemetry), p.timeout)
	hash, err := p.api.PublishHomeEmpty(sctx, b.c, slackID, homeLinkBlocks(p.base(ctx)))
	cancel()
	if err != nil {
		if !errors.Is(err, ErrSlackBudgetDenied) && !errors.Is(err, ErrHomeRateLimited) {
			forget(st)
			markBlankRisk(st, sentAt)
		}
		p.log.Debug("slacksvc: home link view not sent", "error", Redact(err.Error()))
		return clearResult{dropped: true}
	}
	p.recordAck(st, hash)
	st.fp = ""
	return clearResult{}
}

// clearInline runs Clear(S) inside another job (an open with no link, a fence that found the link
// moved, the handoff). It is hook-kind, and a clear that must retry is queued as a hook clear so
// the revocation work survives the job that asked for it.
func (p *HomePublisher) clearInline(ctx context.Context, b *homeBind, slackID string) clearResult {
	res := p.clearSlack(ctx, b, slackID, true, 0)
	if !res.retryAt.IsZero() {
		fails := 0
		if res.failed {
			fails = 1
		}
		p.putHookClear(slackID, res.retryAt, fails)
	}
	return res
}

// runClear runs one queued clear. A retry re-queues it where it came from.
func (p *HomePublisher) runClear(ctx context.Context, c *homeClear) {
	b, err := p.bind(ctx)
	if err != nil {
		if at, ok := p.installDeferredWake(err); ok {
			// Not a failure: like the budget-wake path the clear waits with its count reset.
			p.requeueClear(c, at, false)
			return
		}
		if p.bindFailed(err) {
			// No bot token: the clear stays queued (a token may be added later), a wake per interval
			// and no failure counted.
			p.requeueClear(c, p.now().Add(homeSweepInterval), false)
			return
		}
		p.requeueClear(c, p.now().Add(homeBackoffDelay(c.fails)), true)
		return
	}
	res := p.clearSlack(ctx, b, c.slack, c.hook, c.fails)
	if !res.retryAt.IsZero() {
		p.requeueClear(c, res.retryAt, res.failed)
	}
}

func (p *HomePublisher) requeueClear(c *homeClear, at time.Time, failed bool) {
	next := *c
	next.readyAt = at
	if failed {
		next.fails++
	} else {
		next.fails = 0
	}
	if c.hook {
		p.putHookClear(next.slack, next.readyAt, next.fails)
		return
	}
	if _, ok := p.recheck.get(next.slack); !ok {
		p.recheck.put(next.slack, &next)
	}
}

// runOwner rechecks every populated row of one owner: each becomes a hook clear, which compares it
// with the current link. A full page also requests a sweep.
func (p *HomePublisher) runOwner(ctx context.Context, j *homeOwnerJob) {
	retry := func(at time.Time, fails int) {
		next := *j
		next.readyAt, next.fails = at, fails
		p.mu.Lock()
		if _, ok := p.hookOwners.get(j.owner); !ok {
			if p.hookOwners.size() >= homeInputCap {
				// No room to retry the owner key: a repair sweep rechecks its rows instead.
				p.sweepReq = true
				p.inputDrops++
			} else {
				p.hookOwners.put(j.owner, &next)
			}
		}
		p.mu.Unlock()
	}
	backoff := func() { retry(p.now().Add(homeBackoffDelay(j.fails)), j.fails+1) }
	b, err := p.bind(ctx)
	if err != nil {
		if at, ok := p.installDeferredWake(err); ok {
			// The owner job has no non-failure reset path, so it keeps its count.
			retry(at, j.fails)
			return
		}
		if p.bindFailed(err) {
			// No bot token: the owner key stays queued (a token may be added later), a wake per
			// interval and no failure counted.
			retry(p.now().Add(homeSweepInterval), 0)
			return
		}
		backoff()
		return
	}
	rows, err := db(ctx, func(c context.Context) ([]store.SlackHomeView, error) {
		return p.store.ListSlackHomeViewsForOwner(c, store.ListSlackHomeViewsForOwnerParams{InstallKey: b.key, UserID: j.owner})
	})
	if err != nil {
		p.warn("home owner rows read failed", err)
		backoff()
		return
	}
	p.mu.Lock()
	if len(rows) >= homeOwnerListCap {
		p.sweepReq = true
	}
	for _, r := range rows {
		p.putHookClearLocked(r.SlackUserID, time.Time{}, 0)
	}
	p.mu.Unlock()
}

// ---- Refresh(S) ----------------------------------------------------------------------------

// homeNext is what one attempt of a refresh asks for.
type homeNext uint8

const (
	homeNextDone  homeNext = iota // finished (or waits for the next trigger)
	homeNextDefer                 // keep the open pending and wake at `at`
	homeNextRerun                 // run again from step 2 now
)

type homeAttempt struct {
	next homeNext
	at   time.Time
}

func doneAttempt() homeAttempt              { return homeAttempt{next: homeNextDone} }
func deferAttempt(at time.Time) homeAttempt { return homeAttempt{next: homeNextDefer, at: at} }

// runOpen runs one open: bind the installation, drop an open for another one, refresh.
func (p *HomePublisher) runOpen(ctx context.Context, o *homeOpenJob) {
	b, err := p.bind(ctx)
	if err != nil {
		if at, ok := p.installDeferredWake(err); ok {
			p.deferOpen(o, at)
			return
		}
		if p.bindFailed(err) {
			return // no bot token: opens arrive only over the socket, which needs one; drop it
		}
		p.deferOpen(o, p.failAt(&o.fails))
		return
	}
	// Install binding (item 3): an open for another installation is dropped BEFORE any resolve,
	// Home read or publish: its view hash describes another installation's view.
	if o.origin != b.key {
		p.originDrops++
		p.log.Debug("slacksvc: home open for another installation dropped", "dropped", p.originDrops)
		return
	}
	if at := p.refresh(ctx, b, o); !at.IsZero() {
		p.deferOpen(o, at)
	}
}

// deferOpen keeps o pending with a wake. A newer open of the same key (it arrived while o ran)
// supersedes it.
func (p *HomePublisher) deferOpen(o *homeOpenJob, at time.Time) {
	o.readyAt = at
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.opens.get(homeOpenKey{origin: o.origin, slack: o.slack}); ok {
		return
	}
	p.putOpenLocked(o)
}

// failAt counts a failure and returns its backoff wake.
func (p *HomePublisher) failAt(fails *int) time.Time {
	at := p.now().Add(homeBackoffDelay(*fails))
	*fails++
	return at
}

// refresh is Refresh(S) for one open: attempts from step 2 until one finishes or defers.
func (p *HomePublisher) refresh(ctx context.Context, b *homeBind, o *homeOpenJob) time.Time {
	if o.preClear {
		// The handoff's second clear, after the previous owner's send window closed.
		o.preClear = false
		if res := p.clearInline(ctx, b, o.slack); !res.retryAt.IsZero() {
			return res.retryAt
		}
	}
	for range homeMaxReruns {
		a := p.attempt(ctx, b, o)
		switch a.next {
		case homeNextDone:
			return time.Time{}
		case homeNextDefer:
			return a.at
		}
	}
	p.log.Warn("slacksvc: home refresh gave up re-running")
	return time.Time{}
}

// attempt is steps 2 to 8 of Refresh(S) once.
func (p *HomePublisher) attempt(ctx context.Context, b *homeBind, o *homeOpenJob) homeAttempt {
	// 2. Resolve. No link: Clear(S), and the open is finished (an unlinked, unconfirmed or
	// deactivated Slack id gets the link view and no Home read).
	link, err := db(ctx, func(c context.Context) (store.ResolveSlackHomeLinkRow, error) {
		return p.store.ResolveSlackHomeLink(c, o.slack)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			p.clearInline(ctx, b, o.slack)
			return doneAttempt()
		}
		p.warn("home link read failed", err)
		return deferAttempt(p.failAt(&o.fails))
	}
	// A change was queued for one (owner, generation). When the Slack id's link is anyone else's now
	// (relinked, re-confirmed), what it was queued with is not for whoever holds the id: no read, no
	// publish. Clear(S) is the same recheck request every link change makes, so it sends nothing when
	// the current link already owns the row.
	if o.kind == homeRefreshChange && (link.UserID != o.owner || link.LinkGeneration != o.gen) {
		p.clearInline(ctx, b, o.slack)
		return doneAttempt()
	}
	r := &homeRefresh{
		p: p, b: b, o: o, st: p.state(o.slack), prio: o.kind.priority(),
		owner: link.UserID, gen: link.LinkGeneration,
	}
	return r.run(ctx)
}

// homeRefresh is one attempt of one open, from the resolved link to the send.
type homeRefresh struct {
	p     *HomePublisher
	b     *homeBind
	o     *homeOpenJob
	st    *homeSlack
	prio  Priority
	owner uuid.UUID
	gen   string

	base   string
	blocks []slack.Block
	fp     string
	hash   string
	seq    int64
	t0     time.Time
	// fills are the anchors the render's thread links wanted a permalink for.
	fills []homeFillTarget
}

func (r *homeRefresh) run(ctx context.Context) homeAttempt {
	p := r.p
	// 3. Pre-read gate: per-id spacing and budget room. Otherwise wait, so no Home read happens
	// under exhaustion.
	if at := p.gate(r.st, r.prio, r.o.exempt); !at.IsZero() {
		return deferAttempt(at)
	}
	// 4. Read and render. A render equal to the last acknowledged one is a no-op, except when an
	// open reports a Slack view that differs from what we last put there.
	r.st.lastRead = p.now()
	data, err := db(ctx, func(c context.Context) (HomeData, error) { return p.source.Home(c, r.owner) })
	if err != nil {
		p.warn("home read failed", err)
		return deferAttempt(p.failAt(&r.o.fails))
	}
	r.base = p.base(ctx)
	// The thread links are read here, ahead of the fence: nothing that reads the link or the database
	// may run between the fence and the send.
	var links map[uuid.UUID]string
	links, r.fills = r.threadLinks(ctx, data)
	r.blocks = homeBlocks(data, r.base, links)
	r.fp = homeFingerprint(r.blocks)
	if r.st.fpMatches(r.owner, r.gen, r.fp) && !r.repairs() {
		// Slack already shows exactly this owner's render (its last acknowledged one), so the
		// owner is a viewer whatever the index forgot (an eviction) since, and the permalinks this
		// render wanted are asked for as after a publish: a re-anchored run whose row was a web
		// link before and is one now would otherwise never get its thread link.
		if r.o.kind == homeRefreshOpen {
			p.viewers.set(r.owner, r.b.key, r.o.slack, r.gen)
		}
		p.queueFill(r.b.key, r.o.slack, r.fills)
		return doneAttempt()
	}
	// 5. Hash.
	r.hash = pickHash(r.st, r.o)
	if r.hash == "" {
		hash, a := r.bootstrap(ctx)
		if a != nil {
			return *a
		}
		r.hash = hash
	}
	// 6. Pre-fence gate. Nothing that reads the link or the ledger runs between the fence and the
	// send; the verified DM and the anchors were read at step 4.
	if !p.budget.Admissible(MethodViewsPublish, r.prio) {
		return deferAttempt(p.budgetWake(r.prio))
	}
	// 7. Fence: the final read of the link and the ledger write in one statement. t0 is taken
	// before it, so the send deadline already counts the time the statement takes.
	r.t0 = p.now()
	seq, err := db(ctx, func(c context.Context) (int64, error) {
		return p.store.UpsertSlackHomeViewPopulated(c, store.UpsertSlackHomeViewPopulatedParams{
			InstallKey: r.b.key, SlackUserID: r.o.slack, LinkGeneration: r.gen,
			SendWindowSeconds: (p.timeout + homeSendMargin).Seconds(), UserID: r.owner,
		})
	})
	switch {
	case err == nil:
		r.seq = seq
	case errors.Is(err, pgx.ErrNoRows):
		// The link moved or the row is held for another owner: nobody is a viewer of this Slack id.
		p.viewers.dropSlack(r.o.slack)
		return r.handoff(ctx)
	default:
		// No send. The statement may have committed (a lost reply); the row then stays populated
		// and pending, which is the safe side.
		p.warn("home fence failed", err)
		return deferAttempt(p.failAt(&r.o.fails))
	}
	// 8. Send.
	return r.send(ctx)
}

// repairs: an open whose event hash is non-empty, differs from the hash of our last acknowledged
// call and arrived after it. Slack's stored view is then not what we put there, so the open
// republishes even though the render is unchanged.
func (r *homeRefresh) repairs() bool {
	o := r.o
	return o.kind == homeRefreshOpen && o.hash != "" && o.hash != r.st.ackHash && o.arrivedAt.After(r.st.ackAt)
}

// pickHash chooses the hash to publish against: the newer of the open event's hash (by arrival)
// and the one our last acknowledged call returned (by when we got it). An event hash older than
// our latest acknowledged call describes a view we have since replaced and is discarded.
func pickHash(st *homeSlack, o *homeOpenJob) string {
	ev := o.hash
	if ev != "" && o.arrivedAt.Before(st.ackAt) {
		ev = ""
	}
	switch {
	case ev != "" && st.hasHash:
		if o.arrivedAt.After(st.hashAt) {
			return ev
		}
		return st.hash
	case ev != "":
		return ev
	case st.hasHash:
		return st.hash
	}
	return ""
}

// bootstrap gets a hash with no event hash and no remembered one: an unconditional neutral view
// whose acknowledgement carries the hash of the view it put there. It returns the hash, or the
// attempt to return when none could be had (a hashless acknowledgement retries after spacing, up
// to homeBootstrapRetries times; the bootstrap pair counts as one publish for spacing).
func (r *homeRefresh) bootstrap(ctx context.Context) (string, *homeAttempt) {
	p, o := r.p, r.o
	if o.bootstraps > homeBootstrapRetries {
		p.log.Debug("slacksvc: home bootstrap gave up; the open waits for its next trigger")
		return "", ptr(doneAttempt())
	}
	o.bootstraps++
	now := p.now()
	sentAt := now
	sctx, cancel := context.WithTimeout(WithSlackPriority(ctx, r.prio), p.timeout)
	hash, err := p.api.PublishHomeEmpty(sctx, r.b.c, o.slack, homeBlankBlocks(r.base))
	cancel()
	switch {
	case err == nil:
		p.recordAck(r.st, hash)
		r.st.fp = ""
		if hash != "" {
			return hash, nil
		}
		r.st.lastSend = now // retry after spacing, like a populated attempt
		return "", ptr(deferAttempt(now.Add(homeSpacing)))
	case errors.Is(err, ErrSlackBudgetDenied), errors.Is(err, ErrHomeRateLimited):
		o.bootstraps-- // nothing was applied: not an attempt
		return "", ptr(deferAttempt(p.budgetWake(r.prio)))
	default:
		p.warn("home bootstrap failed", err)
		forget(r.st)
		markBlankRisk(r.st, sentAt)
		return "", ptr(doneAttempt())
	}
}

func ptr[T any](v T) *T { return &v }

// handoff is the fence's ErrNoRows: the link moved, or the row is held for another owner or
// generation. The open stays pending; Clear(S) runs inline (its recheck sees the mismatch and
// sends the neutral view). Then the open re-runs from step 2, subject to the Home-read spacing, if
// that clear was dropped by its own recheck, retired the row, or went out after the previous
// owner's send window. Otherwise the clear went out inside the window, where the fence still
// refuses a takeover: the open waits window_remaining + 1 s (a database-clock figure, measured out
// on our own clock; the T13 tests run it with the database clock 10 s ahead and behind), clears
// again and re-runs. At most homeHandoffRounds completed clears per open; then it waits for its
// next trigger. A clear that must retry counts no round.
func (r *homeRefresh) handoff(ctx context.Context) homeAttempt {
	p, o := r.p, r.o
	if o.round >= homeHandoffRounds {
		p.log.Debug("slacksvc: home handoff bound reached; the open waits for its next trigger")
		return doneAttempt()
	}
	res := p.clearInline(ctx, r.b, o.slack)
	if !res.retryAt.IsZero() {
		// A clear that must retry (a transient failure, or the budget) uses no round: the open
		// stays pending behind the clear's own backoff and resumes when it next runs.
		return deferAttempt(res.retryAt) // the open follows its clear's next attempt
	}
	o.round++
	if res.dropped || res.retired || res.windowRemaining <= 0 {
		return homeAttempt{next: homeNextRerun}
	}
	o.preClear = true
	wait := time.Duration(res.windowRemaining*float64(time.Second)) + time.Second
	return deferAttempt(p.now().Add(wait))
}

// send is step 8: the populated publish, with deadline t0 + SlackHTTPTimeout.
func (r *homeRefresh) send(ctx context.Context) homeAttempt {
	p, o, st := r.p, r.o, r.st
	now := p.now()
	deadline := r.t0.Add(p.timeout)
	if !now.Before(deadline) {
		// The fence returned too late for a send to finish inside the window it recorded.
		p.settle(ctx, r.b.key, o.slack, r.seq)
		return deferAttempt(p.failAt(&o.fails))
	}
	st.lastSend = now
	o.exempt = false
	sctx, cancel := context.WithTimeout(WithSlackPriority(ctx, r.prio), deadline.Sub(now))
	hash, err := p.api.PublishHomePopulated(sctx, r.b.c, o.slack, r.blocks, r.hash)
	cancel()
	switch {
	case err == nil:
		p.settle(ctx, r.b.key, o.slack, r.seq)
		p.recordAck(st, hash)
		// While a late hashless empty view may still land, no refresh may skip on the fingerprint:
		// leaving it unrecorded makes every open or change refresh republish against the
		// acknowledged hash, so a late blank surfaces as a hash conflict that the existing re-run
		// (forget, bootstrap, populated) repairs. Best effort, see homeSlack.blankRiskUntil.
		if p.now().Before(st.blankRiskUntil) {
			st.fp = ""
		} else {
			st.fp, st.fpOwner, st.fpGen = r.fp, r.owner, r.gen
		}
		// A definite populated success: the owner's Home is on display, so their run changes
		// publish, and the permalinks this render wanted are asked for next.
		p.viewers.set(r.owner, r.b.key, o.slack, r.gen)
		p.queueFill(r.b.key, o.slack, r.fills)
		return doneAttempt()
	case errors.Is(err, ErrHomeHashConflict):
		// Not applied. The cache is stale: forget it and re-run once, from the cleared cache and
		// without the event hash, exempt from spacing. Slack's view is not what we think it is, so
		// the Slack id is no viewer until a send succeeds.
		p.settle(ctx, r.b.key, o.slack, r.seq)
		forget(st)
		p.viewers.dropSlack(o.slack)
		if o.conflicts >= 1 {
			return doneAttempt()
		}
		o.conflicts++
		o.hash, o.exempt = "", true
		return homeAttempt{next: homeNextRerun}
	case errors.Is(err, ErrHomeRateLimited), errors.Is(err, ErrSlackBudgetDenied):
		// Not applied (a 429, or no call was made): settle the request and wake with the budget.
		// The resume rule: a new fence and a new seq, never a send on this final read.
		p.settle(ctx, r.b.key, o.slack, r.seq)
		return deferAttempt(p.budgetWake(r.prio))
	case errors.Is(err, ErrHomeNoRequestHash):
		p.settle(ctx, r.b.key, o.slack, r.seq)
		return doneAttempt()
	default:
		// Ambiguous: Slack may or may not have applied it. pending_publish stays, the cache is
		// forgotten, and the open retries at its next trigger.
		p.warn("home publish failed", err)
		forget(st)
		return doneAttempt()
	}
}

// settle marks the populated request of seq as having a known, definite outcome.
func (p *HomePublisher) settle(ctx context.Context, key, slackID string, seq int64) {
	n, err := db(ctx, func(c context.Context) (int64, error) {
		return p.store.ResolveSlackHomePublish(c, store.ResolveSlackHomePublishParams{InstallKey: key, SlackUserID: slackID, PublishSeq: seq})
	})
	switch {
	case err != nil:
		// The row stays pending: only a longer hold, never a missed clear.
		p.warn("home publish not settled", err)
	case n == 0:
		p.log.Debug("slacksvc: home publish superseded before it settled")
	}
}

// gate is the pre-read gate of step 3: the time to wait until (zero when a read may go ahead).
// Spacing covers both the last Home read and the last populated attempt of the id; the budget
// check is non-consuming, one clock read.
func (p *HomePublisher) gate(st *homeSlack, prio Priority, exempt bool) time.Time {
	now := p.now()
	var at time.Time
	if !exempt {
		last := st.lastRead
		if st.lastSend.After(last) {
			last = st.lastSend
		}
		if t := last.Add(homeSpacing); t.After(now) {
			at = t
		}
	}
	if !p.budget.Admissible(MethodViewsPublish, prio) {
		if t := p.budgetWake(prio); t.After(at) {
			at = t
		}
	}
	return at
}

// budgetWake is when a views.publish at prio will be admitted: NextAdmit rounds down, so the wake
// is one millisecond later. An unlimited budget that still refused (a 429 with no budget wired)
// waits the minimum backoff.
func (p *HomePublisher) budgetWake(prio Priority) time.Time {
	return p.budgetWakeFor(MethodViewsPublish, prio)
}

// budgetWakeFor is budgetWake for any method (the permalink fills wait on chat.getPermalink).
func (p *HomePublisher) budgetWakeFor(method string, prio Priority) time.Time {
	now := p.now()
	at := p.budget.NextAdmit(method, prio)
	switch {
	case at.IsZero():
		at = now.Add(homeBackoffMin)
	case at.Before(now):
		at = now
	}
	return at.Add(time.Millisecond)
}

// ---- the repair sweep ----------------------------------------------------------------------

// homeSweep is one repair sweep: back-to-back passes of at most HomeRecheckBatch rows.
type homeSweep struct {
	began time.Time
	// start is the database clock at the first pass's claim: a row whose prev_checked_at is not
	// before it was already claimed by this sweep, which means the sweep has wrapped around.
	start   time.Time
	started bool
}

// runPassJob runs one pass of the sweep (starting one if none is active), contained like any job.
func (p *HomePublisher) runPassJob(ctx context.Context) {
	p.lastWasPass = true
	if p.sweep == nil {
		p.sweep = &homeSweep{began: p.now()}
		p.mu.Lock()
		requested, dropped := p.sweepReq, p.inputDrops
		p.sweepReq = false
		p.mu.Unlock()
		if requested {
			p.log.Info("slacksvc: home repair sweep requested", "dropped_inputs", dropped)
		}
	}
	defer func() {
		// A panicking pass must not spin: end the sweep and wait for the next interval.
		if r := recover(); r != nil {
			p.log.Error("slacksvc: home publisher job panicked", "job", "pass",
				"panic", Redact(fmt.Sprint(r)), "stack", Redact(string(debug.Stack())))
			p.endSweep()
		}
	}()
	p.pass(ctx)
}

// pass claims one batch of populated rows (every claimed row's checked_at advances) and queues a
// re-check clear for each mismatch. The sweep ends when a pass returns fewer rows than the batch,
// or reaches a row this sweep already claimed. A pass acts only on rows not claimed since the
// sweep began, and never on another installation's rows (the claim is install-scoped).
func (p *HomePublisher) pass(ctx context.Context) {
	b, err := p.bind(ctx)
	if err != nil {
		if at, ok := p.installDeferredWake(err); ok {
			p.sweepRetryAt = at // a rate limit is not a read failure: sweepFails stays
			return
		}
		if p.bindFailed(err) {
			// No bot token: not a read error (no backoff, sweepFails unchanged); look again in a
			// whole interval. runPassJob made the sweep, so sweepRetryAt is what passDue reads.
			p.sweepRetryAt = p.now().Add(homeSweepInterval)
			return
		}
		p.passFailed()
		return
	}
	rows, err := db(ctx, func(c context.Context) ([]store.ClaimSlackHomeRecheckRow, error) {
		return p.store.ClaimSlackHomeRecheck(c, store.ClaimSlackHomeRecheckParams{InstallKey: b.key, MaxRows: HomeRecheckBatch})
	})
	if err != nil {
		p.warn("home recheck claim failed", err)
		p.passFailed()
		return
	}
	p.sweepFails, p.sweepRetryAt = 0, time.Time{}
	if p.sweep == nil { // the first bind of an installation drops the sweep that was running
		p.sweep = &homeSweep{began: p.now()}
	}
	sw := p.sweep
	if !sw.started && len(rows) > 0 {
		sw.start, sw.started = rows[0].ClaimedAt.Time, true
		if !rows[0].ClaimedAt.Valid {
			sw.start = p.now()
		}
	}
	stop := len(rows) < HomeRecheckBatch
	for _, row := range rows {
		if row.PrevCheckedAt.Valid && !row.PrevCheckedAt.Time.Before(sw.start) {
			stop = true
			break
		}
		if row.Mismatch {
			p.queueRecheck(row.SlackUserID)
		}
	}
	if stop {
		p.endSweep()
	}
}

// queueRecheck queues a re-check clear unless a clear of that id is already queued.
func (p *HomePublisher) queueRecheck(slackID string) {
	p.mu.Lock()
	_, hooked := p.hookIDs.get(slackID)
	p.mu.Unlock()
	if hooked {
		return
	}
	if _, ok := p.recheck.get(slackID); !ok {
		p.recheck.put(slackID, &homeClear{slack: slackID})
	}
}

func (p *HomePublisher) passFailed() {
	p.sweepRetryAt = p.now().Add(homeBackoffDelay(p.sweepFails))
	p.sweepFails++
}

// endSweep schedules the next periodic sweep: homeSweepInterval after this one began, or after it
// ended when it ran longer than that.
func (p *HomePublisher) endSweep() {
	now := p.now()
	began := now
	if p.sweep != nil {
		began = p.sweep.began
	}
	next := began.Add(homeSweepInterval)
	if !next.After(now) {
		next = now.Add(homeSweepInterval)
	}
	p.nextSweepAt = next
	p.sweep = nil
}

// ---- helpers -------------------------------------------------------------------------------

// db runs one store call or Home read under homeDBTimeout.
func db[T any](ctx context.Context, f func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, homeDBTimeout)
	defer cancel()
	return f(ctx)
}

// homeBackoffDelay is the read-error backoff after `fails` earlier failures: 5 s, doubling, 60 s.
func homeBackoffDelay(fails int) time.Duration {
	d := homeBackoffMin
	for range fails {
		d *= 2
		if d >= homeBackoffMax {
			return homeBackoffMax
		}
	}
	return d
}

func (p *HomePublisher) base(ctx context.Context) string {
	if p.baseURL == nil {
		return ""
	}
	base, _ := p.baseURL(ctx)
	return base
}

// warn logs err through Redact, at most once per homeWarnEvery per message (Debug otherwise). It
// never carries a Slack user id, an owner id or any view content.
func (p *HomePublisher) warn(msg string, err error) {
	now := p.now()
	if last, ok := p.warned[msg]; ok && now.Sub(last) < homeWarnEvery {
		p.log.Debug("slacksvc: "+msg, "error", Redact(err.Error()))
		return
	}
	p.warned[msg] = now
	p.log.Warn("slacksvc: "+msg, "error", Redact(err.Error()))
}

// ---- an ordered, keyed queue ---------------------------------------------------------------

// homeQueue is an insertion-ordered map: O(1) put, get and remove, and a scan in arrival order for
// the first entry a predicate accepts. Not safe for concurrent use; the input queues are guarded
// by HomePublisher.mu.
type homeQueue[K comparable, V any] struct {
	idx        map[K]*homeQueueNode[K, V]
	head, tail *homeQueueNode[K, V]
}

type homeQueueNode[K comparable, V any] struct {
	key        K
	val        V
	prev, next *homeQueueNode[K, V]
}

func newHomeQueue[K comparable, V any]() *homeQueue[K, V] {
	return &homeQueue[K, V]{idx: map[K]*homeQueueNode[K, V]{}}
}

func (q *homeQueue[K, V]) size() int { return len(q.idx) }

func (q *homeQueue[K, V]) get(k K) (V, bool) {
	if n, ok := q.idx[k]; ok {
		return n.val, true
	}
	var zero V
	return zero, false
}

// put appends k, and reports false (leaving the queue unchanged) when it is already present.
func (q *homeQueue[K, V]) put(k K, v V) bool {
	if _, ok := q.idx[k]; ok {
		return false
	}
	n := &homeQueueNode[K, V]{key: k, val: v, prev: q.tail}
	if q.tail != nil {
		q.tail.next = n
	} else {
		q.head = n
	}
	q.tail = n
	q.idx[k] = n
	return true
}

// remove deletes k when present.
func (q *homeQueue[K, V]) remove(k K) {
	if n, ok := q.idx[k]; ok {
		q.unlink(n)
	}
}

// set replaces the value of k in place, or appends it.
func (q *homeQueue[K, V]) set(k K, v V) {
	if n, ok := q.idx[k]; ok {
		n.val = v
		return
	}
	q.put(k, v)
}

func (q *homeQueue[K, V]) unlink(n *homeQueueNode[K, V]) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		q.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		q.tail = n.prev
	}
	delete(q.idx, n.key)
}

// takeFirst removes and returns the first entry accepted by ok.
func (q *homeQueue[K, V]) takeFirst(ok func(V) bool) (V, bool) {
	for n := q.head; n != nil; n = n.next {
		if ok(n.val) {
			q.unlink(n)
			return n.val, true
		}
	}
	var zero V
	return zero, false
}

func (q *homeQueue[K, V]) each(f func(V)) {
	for n := q.head; n != nil; n = n.next {
		f(n.val)
	}
}
