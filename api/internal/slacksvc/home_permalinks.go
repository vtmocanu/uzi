package slacksvc

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Thread links on the Home (PRD #4848 D8, plan section 5 "Permalinks").
//
// A row links to its run's DM thread only when ALL of these hold at the time of the publish:
//   - the owner's verified DM (DeliveryVerifier.VerifiedDM) is a match, and is the DM of the Slack id
//     being published to;
//   - the run has a live anchor (owner-scoped, not invalidated) whose channel is that verified DM;
//   - the permalink cache holds a permalink for the full anchor (install, run, channel, root_ts).
//
// Every other row keeps its web link. The links are computed after the Home read and BEFORE the
// fence: nothing that reads the link or the database runs between the fence and the send, so a
// revocation that commits after the fence is handled by the same hook clear as any other.
//
// Permalinks are filled lazily by a separate fill job queued after a refresh (including one skipped
// as unchanged): at most homeFillsPerRefresh chat.getPermalink calls per refresh, one budget
// admission each, one call per scheduling step so a queued clear is served before the next call. A
// fill never forces a republish: the row picks the thread link up on a later one.

const (
	// homePermalinkCap bounds the permalink cache; the oldest entry goes first.
	homePermalinkCap = 1000
	// homeFillsPerRefresh is the most chat.getPermalink calls one refresh's fill job makes.
	homeFillsPerRefresh = 10
	// homeEpochCap bounds the per-run epoch map. Past it the map is dropped and every run's epoch
	// moves (see homePermalinks.floor), which can only discard a fill result, never accept a stale one.
	homeEpochCap = 4096
	// homeFillRetry is how long a permalink that could not be had (an error, or a result the checks
	// refused) is not asked for again, so a deleted message costs one call, not ten per publish.
	homeFillRetry = 10 * time.Minute
)

// permKey is the full anchor triple under an installation: an anchor move (a re-anchor after a
// relink) is a different key, so the old entry can never serve the new anchor.
type permKey struct {
	install     string
	run         uuid.UUID
	channel, ts string
}

type permEntry struct {
	url  string
	used uint64
}

// homePermalinks is the bounded permalink cache plus the per-run epochs. It is the one part of the
// publisher another goroutine writes (AnchorMoved), so it has its own lock; the publisher's goroutine
// reads and writes it through the same methods.
type homePermalinks struct {
	mu      sync.Mutex
	entries map[permKey]*permEntry
	failed  map[permKey]time.Time // not asked for again before this time
	epochs  map[uuid.UUID]uint64  // run -> the epoch its last anchor move set
	// gen is the last epoch handed out; floor is the epoch every run has at least, raised when the
	// epoch map is dropped.
	gen, floor, tick uint64
}

func newHomePermalinks() *homePermalinks {
	return &homePermalinks{
		entries: map[permKey]*permEntry{}, failed: map[permKey]time.Time{}, epochs: map[uuid.UUID]uint64{},
	}
}

func (c *homePermalinks) epochLocked(run uuid.UUID) uint64 { return max(c.epochs[run], c.floor) }

func (c *homePermalinks) epoch(run uuid.UUID) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epochLocked(run)
}

// epochsOf is the epoch of each run, read together.
func (c *homePermalinks) epochsOf(runs []uuid.UUID) map[uuid.UUID]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[uuid.UUID]uint64, len(runs))
	for _, id := range runs {
		out[id] = c.epochLocked(id)
	}
	return out
}

func (c *homePermalinks) get(k permKey) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok {
		return "", false
	}
	c.tick++
	e.used = c.tick
	return e.url, true
}

// put stores url for k, unless the run's epoch is no longer the one the fill was queued under (the
// anchor moved meanwhile): the check and the store are one critical section, so an AnchorMoved
// cannot slip between them. It reports whether the entry was stored.
func (c *homePermalinks) put(k permKey, url string, epoch uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epochLocked(k.run) != epoch {
		return false
	}
	if _, ok := c.entries[k]; !ok && len(c.entries) >= homePermalinkCap {
		c.evictOldestLocked()
	}
	c.tick++
	c.entries[k] = &permEntry{url: url, used: c.tick}
	delete(c.failed, k)
	return true
}

func (c *homePermalinks) evictOldestLocked() {
	var oldest permKey
	var least uint64
	first := true
	for k, e := range c.entries {
		if first || e.used < least {
			oldest, least, first = k, e.used, false
		}
	}
	if !first {
		delete(c.entries, oldest)
	}
}

// fail remembers that k could not be had, until `until`, under the same epoch rule as put.
func (c *homePermalinks) fail(k permKey, epoch uint64, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epochLocked(k.run) != epoch {
		return
	}
	if len(c.failed) >= homePermalinkCap {
		clear(c.failed)
	}
	c.failed[k] = until
}

func (c *homePermalinks) isFailed(k permKey, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.failed[k]
	return ok && now.Before(until)
}

// moved is an anchor move of run: its entries and failure memos go, and its epoch advances, so a fill
// queued before the move can no longer store a result.
func (c *homePermalinks) moved(run uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k.run == run {
			delete(c.entries, k)
		}
	}
	for k := range c.failed {
		if k.run == run {
			delete(c.failed, k)
		}
	}
	if _, ok := c.epochs[run]; !ok && len(c.epochs) >= homeEpochCap {
		clear(c.epochs)
		c.floor = c.gen
	}
	c.gen++
	c.epochs[run] = c.gen
}

// reset forgets every entry and failure memo (the installation changed: they are keyed by it). The
// epochs stay: an anchor move does not become undone by a token switch.
func (c *homePermalinks) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
	clear(c.failed)
}

func (c *homePermalinks) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// AnchorMoved is the notifier's OnAnchorMoved listener, reduced to the run: its anchor was replaced
// by a fresh root (PRD #4845 re-anchor), so every permalink cached for the old one goes, a fill still
// queued or running for it is discarded, and the run is marked so the Home re-renders without the
// stale link. It is safe from any goroutine and never blocks.
func (p *HomePublisher) AnchorMoved(runID uuid.UUID) {
	if runID == uuid.Nil {
		return
	}
	p.pm.moved(runID)
	p.MarkRun(runID)
}

// HomeVerifier is the one question the thread links ask of the delivery verifier: where is this owner
// reachable right now. *DeliveryVerifier implements it.
type HomeVerifier interface {
	VerifiedDM(ctx context.Context, ownerID uuid.UUID) (channel, slackID string, verdict Verdict)
}

var _ HomeVerifier = (*DeliveryVerifier)(nil)

// homeRowRuns is the runs homeBlocks shows as rows (each section's first homeSectionCap), in render
// order and once each: the runs a thread link can matter for.
func homeRowRuns(d HomeData) []uuid.UUID {
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	add := func(rows []apitypes.RunListItemDTO) {
		for _, r := range rows[:min(len(rows), homeSectionCap)] {
			id, err := uuid.Parse(r.ID)
			if err != nil || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	add(homeDecisions(d.Decisions))
	add(homeRunning(d.Runs))
	add(homeFinished(d.Runs, d.ReadAt))
	return ids
}

// homeFillTarget is one anchor whose permalink a fill asks for. epoch is the run's epoch from before
// the anchor was read.
type homeFillTarget struct {
	run         uuid.UUID
	channel, ts string
	epoch       uint64
}

func (t homeFillTarget) key(install string) permKey {
	return permKey{install: install, run: t.run, channel: t.channel, ts: t.ts}
}

// threadLinks is the link map of one render: the cached permalink of each row whose live anchor is
// the owner's verified DM, and the anchors that qualify but have no cached permalink (the fill
// targets). With no verifier, no verified match for exactly this Slack id, or a failed anchor read it
// is nil: web links only.
func (r *homeRefresh) threadLinks(ctx context.Context, d HomeData) (map[uuid.UUID]string, []homeFillTarget) {
	p := r.p
	if p.verifier == nil {
		return nil, nil
	}
	ids := homeRowRuns(d)
	if len(ids) == 0 {
		return nil, nil
	}
	vctx, cancel := context.WithTimeout(ctx, p.timeout)
	channel, slackID, verdict := p.verifier.VerifiedDM(vctx, r.owner)
	cancel()
	if verdict != VerdictMatch || slackID != r.o.slack || channel == "" {
		return nil, nil
	}
	epochs := p.pm.epochsOf(ids) // before the anchor read: a move after it makes the fill discard
	anchors, err := db(ctx, func(c context.Context) ([]store.ListSlackHomeAnchorsRow, error) {
		return p.store.ListSlackHomeAnchors(c, store.ListSlackHomeAnchorsParams{UserID: r.owner, RunIds: ids})
	})
	if err != nil {
		p.warn("home anchors read failed", err)
		return nil, nil
	}
	byRun := make(map[uuid.UUID]store.ListSlackHomeAnchorsRow, len(anchors))
	for _, a := range anchors {
		byRun[a.RunID] = a
	}
	now := p.now()
	var links map[uuid.UUID]string
	var fills []homeFillTarget
	for _, id := range ids {
		a, ok := byRun[id]
		if !ok || a.ChannelID != channel || a.RootTs == "" {
			continue
		}
		t := homeFillTarget{run: id, channel: a.ChannelID, ts: a.RootTs, epoch: epochs[id]}
		k := t.key(r.b.key)
		if u, ok := p.pm.get(k); ok {
			if links == nil {
				links = map[uuid.UUID]string{}
			}
			links[id] = u
			continue
		}
		if !p.pm.isFailed(k, now) {
			fills = append(fills, t)
		}
	}
	return links, fills
}

// ---- the fill job --------------------------------------------------------------------------

// homeFill is the pending permalink lookups of one Slack id, queued after a refresh.
type homeFill struct {
	origin, slack string
	targets       []homeFillTarget
	calls         int // chat.getPermalink calls made so far (a 429 counts; a denied admission does not)
	readyAt       time.Time
	fails         int
}

// queueFill replaces the pending fill of (install, slack) with the targets of the refresh that just
// finished, a populated publish or one skipped as unchanged (none: the pending one is dropped, the new
// render has nothing to ask for). The fill makes at most homeFillsPerRefresh calls per refresh. A full
// queue drops a new one: a fill is best-effort.
func (p *HomePublisher) queueFill(install, slackID string, targets []homeFillTarget) {
	key := homeOpenKey{origin: install, slack: slackID}
	p.fills.remove(key)
	if len(targets) == 0 {
		return
	}
	if p.fills.size() >= homeInputCap {
		p.log.Debug("slacksvc: home permalink fill dropped: queue full")
		return
	}
	p.fills.put(key, &homeFill{origin: install, slack: slackID, targets: targets})
}

func (p *HomePublisher) takeFill(now time.Time) *homeFill {
	f, _ := p.fills.takeFirst(func(f *homeFill) bool { return !f.readyAt.After(now) })
	return f
}

// deferFill keeps f pending, ready at `at` (zero: now). A newer fill of the same key supersedes it.
func (p *HomePublisher) deferFill(f *homeFill, at time.Time) {
	f.readyAt = at
	key := homeOpenKey{origin: f.origin, slack: f.slack}
	if _, ok := p.fills.get(key); !ok {
		p.fills.put(key, f)
	}
}

// runFill makes at most ONE chat.getPermalink call of f and puts the rest back, so the scheduler's
// next step serves any clear that was queued meanwhile before the next call.
func (p *HomePublisher) runFill(ctx context.Context, f *homeFill) {
	b, err := p.bind(ctx)
	if err != nil {
		if at, ok := p.installDeferredWake(err); ok {
			p.deferFill(f, at)
			return
		}
		if p.bindFailed(err) {
			return // no bot token: there is nothing to fill with; the next publish asks again
		}
		p.deferFill(f, p.failAt(&f.fails))
		return
	}
	if f.origin != b.key {
		return // another installation's anchors and permalinks
	}
	// Drop the targets that need no call: the run's anchor moved since the fill was queued, or the
	// permalink is cached already.
	for len(f.targets) > 0 {
		t := f.targets[0]
		if p.pm.epoch(t.run) == t.epoch {
			if _, cached := p.pm.get(t.key(b.key)); !cached {
				break
			}
		}
		f.targets = f.targets[1:]
	}
	if len(f.targets) == 0 || f.calls >= homeFillsPerRefresh {
		return
	}
	if !p.budget.Admissible(MethodChatGetPermalink, PriorityTelemetry) {
		p.deferFill(f, p.budgetWakeFor(MethodChatGetPermalink, PriorityTelemetry))
		return
	}
	t := f.targets[0]
	f.calls++
	sctx, cancel := context.WithTimeout(WithSlackPriority(ctx, PriorityTelemetry), p.timeout)
	link, err := p.api.GetPermalink(sctx, b.c, t.channel, t.ts)
	cancel()
	switch {
	case err == nil:
		f.targets = f.targets[1:]
		p.storePermalink(b.key, t, link)
	case errors.Is(err, ErrSlackBudgetDenied):
		// No call was made: not an attempt. Retried at the budget's wake.
		f.calls--
		p.deferFill(f, p.budgetWakeFor(MethodChatGetPermalink, PriorityTelemetry))
		return
	case isSlackRateLimited(err):
		// A 429: not applied, and the budget now holds its Retry-After. The target stays; the call
		// counts toward the refresh's allowance, so a Slack that keeps refusing is asked a bounded
		// number of times.
		p.deferFill(f, p.budgetWakeFor(MethodChatGetPermalink, PriorityTelemetry))
		return
	default:
		f.targets = f.targets[1:]
		p.pm.fail(t.key(b.key), t.epoch, p.now().Add(homeFillRetry))
		p.log.Debug("slacksvc: home permalink not available", "error", permalinkLogError(err))
	}
	if len(f.targets) > 0 && f.calls < homeFillsPerRefresh {
		p.deferFill(f, time.Time{})
	}
}

// permalinkLogError is err as the log may carry it. chat.getPermalink is a GET with the channel and the
// message timestamp in its query string, and a transport failure (a refused connection, a timeout, DNS)
// is a *url.Error whose text repeats that URL: only its operation and cause are logged.
func permalinkLogError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Err == nil {
			return Redact(ue.Op)
		}
		return Redact(ue.Op + ": " + ue.Err.Error())
	}
	return Redact(err.Error())
}

// storePermalink caches raw for t unless it fails the checks every URL a button carries must pass: an
// https URL with nothing a Slack link could break on (safeHTTPSURL, which must leave it exactly as it
// came: a permalink that needed escaping is not one Slack made), that the secret scrub and the log
// redaction leave unchanged, and that fits a button. A result that fails is discarded, and not asked
// for again for homeFillRetry.
func (p *HomePublisher) storePermalink(install string, t homeFillTarget, raw string) {
	k := t.key(install)
	u, ok := safeHTTPSURL(raw)
	if !ok || u != raw || ScrubSecrets(u) != u || Redact(u) != u || webURL(u) == "" {
		p.pm.fail(k, t.epoch, p.now().Add(homeFillRetry))
		p.log.Debug("slacksvc: home permalink discarded: not a safe link")
		return
	}
	if !p.pm.put(k, u, t.epoch) {
		p.log.Debug("slacksvc: home permalink discarded: the anchor moved")
	}
}

// isSlackRateLimited reports a Slack HTTP 429 anywhere in err's chain.
func isSlackRateLimited(err error) bool {
	var rl *slack.RateLimitedError
	var sc slack.StatusCodeError
	var scp *slack.StatusCodeError
	return errors.As(err, &rl) ||
		(errors.As(err, &sc) && sc.Code == statusCodeTooMany) ||
		(errors.As(err, &scp) && scp != nil && scp.Code == statusCodeTooMany)
}
