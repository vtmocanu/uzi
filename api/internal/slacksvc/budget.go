package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slack-go/slack"
)

// Priority orders Slack writes competing for one method's admission budget. A lower priority
// needs more free tokens left in the bucket, so a burst of telemetry cannot starve a decision.
type Priority int

const (
	// PriorityTelemetry is for progress and other repeatable narration.
	PriorityTelemetry Priority = iota + 1
	// PriorityStatus is for the run root/status card.
	PriorityStatus
	// PriorityTerminal is for terminal-state edits.
	PriorityTerminal
	// PriorityDecision is for gate and other owner-decision edits. It is the default.
	PriorityDecision
)

// reserve is the minimum number of free tokens a priority needs to be admitted.
func (p Priority) reserve() float64 {
	switch p {
	case PriorityTelemetry:
		return 10
	case PriorityStatus:
		return 5
	case PriorityTerminal:
		return 2
	default: // decision, and anything unrecognised
		return 1
	}
}

const (
	// MethodChatUpdate is the Slack Web API method the budget is registered for with a token
	// bucket.
	MethodChatUpdate = "chat.update"
	// MethodChatPostMessage is registered HOLD-ONLY: Observe records its Retry-After hold, while
	// Admit and NextAdmit keep treating it as unbudgeted (no token bucket), so an ordinary post is
	// observed but never gated or counted. The scheduled posts' own limits live in the pacer
	// (ScheduledReady, paceCall), not in a bucket.
	MethodChatPostMessage = "chat.postMessage"
	// MethodViewsPublish is views.publish, the App Home publish (Slack Tier 4: "100+ per minute").
	MethodViewsPublish = "views.publish"
	// MethodChatGetPermalink is chat.getPermalink, the App Home's message-link lookup.
	MethodChatGetPermalink = "chat.getPermalink"

	// chat.update: capacity 40, refill 40 per minute.
	budgetCapacity     = 40.0
	budgetRefillPerSec = 40.0 / 60.0
	// views.publish: capacity 80, refill 80 per minute.
	viewsPublishCapacity     = 80.0
	viewsPublishRefillPerSec = 80.0 / 60.0
	// chat.getPermalink: capacity 40, refill 40 per minute.
	permalinkCapacity     = 40.0
	permalinkRefillPerSec = 40.0 / 60.0

	budgetDefaultRetry = 30 * time.Second
	statusCodeTooMany  = 429

	// scheduledWindow and scheduledWindowCap are the rolling limit on scheduled chat.postMessage
	// calls: at most scheduledWindowCap call stamps in any scheduledWindow.
	scheduledWindow    = 60 * time.Second
	scheduledWindowCap = 30
	// scheduledChannelGap is the minimum spacing of two scheduled writes to one channel, counted
	// from the previous call's RETURN.
	scheduledChannelGap = time.Second
	// scheduledMaxWait bounds every single wait of a paced call (the channel not-before, then the
	// window room): a longer wait is a refusal. It is also how far away the channel not-before may
	// be for ScheduledReady to still say ready.
	scheduledMaxWait = time.Second
	// scheduledMaxWaits bounds the window-room re-checks of one paced call, so a sleeper that
	// returns early cannot loop forever.
	scheduledMaxWaits = 4
)

// ErrSlackBudgetDenied is returned, without calling Slack, when the admission budget refuses a
// write. Callers decide whether to fall back (an ephemeral) or just log.
var ErrSlackBudgetDenied = errors.New("slack: write denied by the admission budget")

// ErrScheduledPaceRefused is returned, with no Slack request made, when the call-time pacer
// refuses a scheduled chat.postMessage: a Retry-After hold is active, the rolling window has no
// room within the pacer's one second of patience, the channel's not-before is further away than
// that, or the caller's context ended during a wait. A context ended during a wait also satisfies
// errors.Is for its own error.
var ErrScheduledPaceRefused = errors.New("slack: scheduled post refused by the call-time pacer")

type scheduledPaceKey struct{}

// scheduledPaceSlot is the slot WithScheduledPacing puts in a context: the pacer marks refused when
// it refuses a call made under that context, and the poster marks failed when a Post or PostBlocks
// made under it returned an error that is not such a refusal.
type scheduledPaceSlot struct{ refused, failed atomic.Bool }

// WithScheduledPacing marks ctx so every chat.postMessage made under it (Post, PostBlocks) is paced
// by the call-time pacer, and gives it a fresh slot, read back by ScheduledPaceRefused and
// ScheduledPostFailed. An ordinary context carries no mark and posts exactly as before.
func WithScheduledPacing(ctx context.Context) context.Context {
	return context.WithValue(ctx, scheduledPaceKey{}, &scheduledPaceSlot{})
}

// ScheduledPaceRefused reports whether the pacer refused a call made under a context derived from
// WithScheduledPacing (no Slack request was made for it).
func ScheduledPaceRefused(ctx context.Context) bool {
	s, ok := ctx.Value(scheduledPaceKey{}).(*scheduledPaceSlot)
	return ok && s.refused.Load()
}

// ScheduledPostFailed reports whether a Post or PostBlocks made under a context derived from
// WithScheduledPacing returned an error that is not a pacer refusal: the post was tried and failed.
// A step that merely made no post (a failed read, a plan not yet saved) leaves it false.
func ScheduledPostFailed(ctx context.Context) bool {
	s, ok := ctx.Value(scheduledPaceKey{}).(*scheduledPaceSlot)
	return ok && s.failed.Load()
}

// notePacedPost marks ctx's slot failed when err is the error of a post that was tried. A nil error
// and a pacer refusal (no request was made) mark nothing, and neither does an ordinary context.
func notePacedPost(ctx context.Context, err error) {
	if err == nil || errors.Is(err, ErrScheduledPaceRefused) {
		return
	}
	if s, ok := ctx.Value(scheduledPaceKey{}).(*scheduledPaceSlot); ok {
		s.failed.Store(true)
	}
}

func scheduledPacingMarked(ctx context.Context) bool {
	_, ok := ctx.Value(scheduledPaceKey{}).(*scheduledPaceSlot)
	return ok
}

type priorityCtxKey struct{}

// WithSlackPriority tags ctx with the priority the Poster's budget check uses. The default,
// absent a tag, is PriorityDecision.
func WithSlackPriority(ctx context.Context, p Priority) context.Context {
	return context.WithValue(ctx, priorityCtxKey{}, p)
}

func slackPriority(ctx context.Context) Priority {
	if p, ok := ctx.Value(priorityCtxKey{}).(Priority); ok {
		return p
	}
	return PriorityDecision
}

// methodBudget is one method's token bucket. Capacity and refill rate are per method, so a method
// with a higher Slack tier registers a bigger bucket; Admit, Admissible and NextAdmit all read them
// from here.
type methodBudget struct {
	capacity     float64
	refillPerSec float64
	tokens       float64
	last         time.Time
	notBefore    time.Time
	// holdOnly marks a method whose Retry-After hold is recorded but which has no token bucket:
	// Admit, Admissible and NextAdmit treat it as unbudgeted.
	holdOnly bool
}

// tokensAt is what the bucket holds at now: its stored tokens plus the refill since last, capped
// at capacity. It writes nothing, so a reader that must not consume (Admissible, NextAdmit) and
// the consuming Admit share one refill formula.
func (m *methodBudget) tokensAt(now time.Time) float64 {
	tokens := m.tokens
	if elapsed := now.Sub(m.last); elapsed > 0 {
		tokens = min(tokens+elapsed.Seconds()*m.refillPerSec, m.capacity)
	}
	return tokens
}

// SlackBudget is a process-wide, method-keyed admission budget with TryAdmit semantics: nobody
// waits and nothing is reserved. A method that was never registered is unbudgeted, so a later
// method opts in by being registered here. Scheduled chat.postMessage calls are additionally
// paced at the call itself (ScheduledReady, paceCall); that state lives here too.
type SlackBudget struct {
	mu      sync.Mutex
	now     func() time.Time
	methods map[string]*methodBudget

	// paceMu is held across a whole paced call (wait, check, the Slack request, the stamp), so
	// spacing and the window proof never depend on how many goroutines post. It is never taken by
	// ScheduledReady, which only reads under mu.
	paceMu sync.Mutex
	// sleep waits d, returning early with ctx's error when ctx ends. Injectable for tests.
	sleep func(ctx context.Context, d time.Duration) error
	// stamps is the rolling log of scheduled call stamps (the instants calls returned), ascending;
	// chanNotBefore holds, per channel, the earliest instant its next scheduled call may start.
	// Both are written only by paceCall when a call returns, under mu.
	stamps        []time.Time
	chanNotBefore map[string]time.Time
}

// NewSlackBudget builds the production budget, every bucket starting full:
//   - chat.update: capacity 40, refill 40 per minute;
//   - views.publish: capacity 80, refill 80 per minute;
//   - chat.getPermalink: capacity 40, refill 40 per minute;
//   - chat.postMessage: hold-only (its Retry-After hold is recorded; scheduled posts are paced
//     by the call-time pacer, not a bucket).
func NewSlackBudget() *SlackBudget { return newSlackBudget(nil) }

// newSlackBudget is NewSlackBudget with an injectable clock (nil = wall clock).
func newSlackBudget(now func() time.Time) *SlackBudget {
	if now == nil {
		now = time.Now
	}
	b := &SlackBudget{
		now:           now,
		methods:       map[string]*methodBudget{},
		sleep:         pacerSleep,
		chanNotBefore: map[string]time.Time{},
	}
	start := now()
	for _, m := range []struct {
		method       string
		capacity     float64
		refillPerSec float64
	}{
		{MethodChatUpdate, budgetCapacity, budgetRefillPerSec},
		{MethodViewsPublish, viewsPublishCapacity, viewsPublishRefillPerSec},
		{MethodChatGetPermalink, permalinkCapacity, permalinkRefillPerSec},
	} {
		b.methods[m.method] = &methodBudget{
			capacity: m.capacity, refillPerSec: m.refillPerSec, tokens: m.capacity, last: start,
		}
	}
	b.methods[MethodChatPostMessage] = &methodBudget{holdOnly: true}
	return b
}

// pacerSleep is the pacer's default sleeper: wait d, or return ctx's error when it ends first.
func pacerSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Admit reports whether a write on method at prio may proceed, consuming one token when it does.
// A nil budget admits everything.
func (b *SlackBudget) Admit(method string, prio Priority) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.methods[method]
	if !ok || m.holdOnly {
		return true
	}
	now := b.now()
	if elapsed := now.Sub(m.last); elapsed > 0 {
		m.tokens = m.tokensAt(now)
		m.last = now
	}
	if now.Before(m.notBefore) {
		return false
	}
	if m.tokens < prio.reserve() {
		return false
	}
	m.tokens--
	return true
}

// Admissible reports whether Admit(method, prio) would admit right now, consuming nothing and
// writing nothing: it is the non-consuming twin of Admit. It evaluates, under ONE clock read, the
// refill, then the 429 notBefore, then the priority's reserve, exactly as Admit does, so the two
// agree on a shared clock. Callers use it as a pre-read gate (is there room for a call I am about
// to prepare?), then call the consuming Admit immediately before the HTTP call. A nil budget and
// an unregistered or hold-only method admit.
//
// Do not build this out of NextAdmit by comparing its result with an earlier clock reading: on
// the wall clock the later NextAdmit read is always after the earlier one, so a full bucket would
// never pass.
func (b *SlackBudget) Admissible(method string, prio Priority) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.methods[method]
	if !ok || m.holdOnly {
		return true
	}
	now := b.now()
	if now.Before(m.notBefore) {
		return false
	}
	return m.tokensAt(now) >= prio.reserve()
}

// retryAfterOf reports whether err is a Slack 429 and, if so, how long Slack asked to wait: the
// RateLimitedError's RetryAfter (budgetDefaultRetry when it is not positive), or budgetDefaultRetry
// for a bare 429 status error. Any other error is (0, false).
func retryAfterOf(err error) (time.Duration, bool) {
	var rl *slack.RateLimitedError
	var sc slack.StatusCodeError
	var scp *slack.StatusCodeError
	switch {
	case errors.As(err, &rl):
		if rl.RetryAfter <= 0 {
			return budgetDefaultRetry, true
		}
		return rl.RetryAfter, true
	case errors.As(err, &sc) && sc.Code == statusCodeTooMany,
		errors.As(err, &scp) && scp != nil && scp.Code == statusCodeTooMany:
		return budgetDefaultRetry, true
	default:
		return 0, false
	}
}

// Observe feeds a Slack call result back: a 429 (slack.RateLimitedError, or a
// slack.StatusCodeError with Code 429) sets the method's notBefore so every admission until then
// is denied (for a hold-only method, so every scheduled call until then is refused). Other errors
// and unregistered methods are ignored.
func (b *SlackBudget) Observe(method string, err error) {
	if b == nil || err == nil {
		return
	}
	wait, limited := retryAfterOf(err)
	if !limited {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.methods[method]
	if !ok {
		return
	}
	if nb := b.now().Add(wait); nb.After(m.notBefore) {
		m.notBefore = nb
	}
}

// NextAdmit is when a write on method at prio would next be admitted: after the 429 window and
// once the bucket holds the priority's reserve. Zero when the budget does not limit the method.
// It consumes nothing.
func (b *SlackBudget) NextAdmit(method string, prio Priority) time.Time {
	if b == nil {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.methods[method]
	if !ok || m.holdOnly {
		return time.Time{}
	}
	now := b.now()
	tokens := m.tokensAt(now)
	at := now
	if need := prio.reserve() - tokens; need > 0 {
		at = now.Add(time.Duration(need / m.refillPerSec * float64(time.Second)))
	}
	if m.notBefore.After(at) {
		at = m.notBefore
	}
	return at
}

// ScheduledReady reports whether a scheduled chat.postMessage burst of n calls to channel at prio
// would be paced without a refusal right now, and when it would be ready. It consumes and records
// nothing (like NextAdmit) and is never used for spacing: the pacer alone stamps, at the call.
// Ready means all of:
//
//   - no chat.postMessage Retry-After hold is active;
//   - the rolling 60 s log has room for n more calls at prio: with c stamps in the last 60 s the
//     free count is 30-c, and the burst needs free >= n + prio.reserve() - 1, so the lowest
//     priority keeps the largest reserve for higher ones and a decision needs just n free (a need
//     above the cap of 30 is read as the cap: an empty window);
//   - the channel's not-before is at most one second away (the pacer waits that out itself).
//
// at is the first instant all three hold (now when ready; zero for a nil budget, which is
// unlimited). n below 1 reads as 1.
func (b *SlackBudget) ScheduledReady(channel string, prio Priority, n int) (bool, time.Time) {
	if b == nil {
		return true, time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	at := now
	if m := b.methods[MethodChatPostMessage]; m != nil && m.notBefore.After(at) {
		at = m.notBefore
	}
	if t := b.windowRoomAtLocked(now, max(n, 1)+int(prio.reserve())-1); t.After(at) {
		at = t
	}
	if nb, ok := b.chanNotBefore[channel]; ok && nb.Add(-scheduledMaxWait).After(at) {
		at = nb.Add(-scheduledMaxWait)
	}
	return !at.After(now), at
}

// ScheduledNotBefore is the earliest instant the next scheduled chat.postMessage to channel may
// start (the previous scheduled call's return plus one second); zero when none is pending. It reads
// and records nothing, so the scheduler can wait that instant out before it commits to a send.
func (b *SlackBudget) ScheduledNotBefore(channel string) time.Time {
	if b == nil {
		return time.Time{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	nb, ok := b.chanNotBefore[channel]
	if !ok || !nb.After(b.now()) {
		return time.Time{}
	}
	return nb
}

// windowRoomAtLocked is the first instant the rolling log has room for need more calls (now when
// it already has). The caller holds mu.
func (b *SlackBudget) windowRoomAtLocked(now time.Time, need int) time.Time {
	need = min(max(need, 1), scheduledWindowCap)
	cutoff := now.Add(-scheduledWindow)
	first := 0
	for first < len(b.stamps) && !b.stamps[first].After(cutoff) {
		first++
	}
	live := b.stamps[first:]
	drop := len(live) - (scheduledWindowCap - need)
	if drop <= 0 {
		return now
	}
	return live[drop-1].Add(scheduledWindow)
}

// paceCall runs call, one scheduled chat.postMessage, under the pacer. The mutex is held across all
// four steps, so a concurrent paced call waits:
//
//  1. wait until channel's not-before (ctx-cancellable, at most scheduledMaxWait);
//  2. check that no Retry-After hold is active and that the rolling log has room for one call at
//     prio (free >= prio.reserve()), waiting if room appears within scheduledMaxWait;
//  3. make the call;
//  4. when it returns, whatever the outcome, stamp r = now into the log and set the channel's
//     not-before to r + 1 s.
//
// Stamping at the return puts every stamp at or after its request, so consecutive requests to one
// channel are at least a second apart and every request in any 60 s window is counted. A refusal
// returns ErrScheduledPaceRefused WITHOUT calling call, stamps nothing, and marks ctx's refusal
// slot. A ctx that ends during a wait yields an error that is also errors.Is that ctx error. A nil
// budget calls straight through.
func (b *SlackBudget) paceCall(ctx context.Context, channel string, prio Priority, call func() error) error {
	if b == nil {
		return call()
	}
	b.paceMu.Lock()
	defer b.paceMu.Unlock()

	if err := ctx.Err(); err != nil {
		return refusePace(ctx, "context ended", err)
	}

	// (1) the channel's not-before.
	b.mu.Lock()
	wait := b.chanNotBefore[channel].Sub(b.now())
	b.mu.Unlock()
	if wait > scheduledMaxWait {
		return refusePace(ctx, "channel not-before too far away", nil)
	}
	if wait > 0 {
		if err := b.sleep(ctx, wait); err != nil {
			return refusePace(ctx, "context ended while waiting for the channel", err)
		}
	}

	// (2) the hold and the window.
	deadline := b.now().Add(scheduledMaxWait)
	need := int(prio.reserve())
	for i := 0; ; i++ {
		b.mu.Lock()
		now := b.now()
		held := false
		if m := b.methods[MethodChatPostMessage]; m != nil {
			held = m.notBefore.After(now)
		}
		roomAt := b.windowRoomAtLocked(now, need)
		b.mu.Unlock()
		if held {
			return refusePace(ctx, "Retry-After hold active", nil)
		}
		if !roomAt.After(now) {
			break
		}
		if roomAt.After(deadline) || i >= scheduledMaxWaits {
			return refusePace(ctx, "no room in the rolling window", nil)
		}
		if err := b.sleep(ctx, roomAt.Sub(now)); err != nil {
			return refusePace(ctx, "context ended while waiting for window room", err)
		}
	}

	// (3) the call, (4) the stamp, also when call panics.
	defer b.stampCall(channel)
	return call()
}

// stampCall is step (4): stamp the return instant and move the channel's not-before.
func (b *SlackBudget) stampCall(channel string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.now()
	b.stamps = append(b.stamps, r)
	slices.SortFunc(b.stamps, time.Time.Compare)
	cutoff := r.Add(-scheduledWindow)
	keep := 0
	for keep < len(b.stamps) && !b.stamps[keep].After(cutoff) {
		keep++
	}
	b.stamps = slices.Delete(b.stamps, 0, keep)
	if nb := r.Add(scheduledChannelGap); nb.After(b.chanNotBefore[channel]) {
		b.chanNotBefore[channel] = nb
	}
	for ch, nb := range b.chanNotBefore {
		if !nb.After(r) {
			delete(b.chanNotBefore, ch)
		}
	}
}

// refusePace marks ctx's refusal slot and builds the refusal error; cause (a ctx or sleeper error)
// stays reachable through errors.Is.
func refusePace(ctx context.Context, why string, cause error) error {
	if s, ok := ctx.Value(scheduledPaceKey{}).(*scheduledPaceSlot); ok {
		s.refused.Store(true)
	}
	if cause != nil {
		return fmt.Errorf("%w: %s: %w", ErrScheduledPaceRefused, why, cause)
	}
	return fmt.Errorf("%w: %s", ErrScheduledPaceRefused, why)
}
