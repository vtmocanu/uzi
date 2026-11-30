package slacksvc

import (
	"context"
	"errors"
	"sync"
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
	// MethodChatUpdate is the Slack Web API method the budget is registered for.
	MethodChatUpdate = "chat.update"

	budgetCapacity     = 40.0
	budgetRefillPerSec = 40.0 / 60.0
	budgetDefaultRetry = 30 * time.Second
	statusCodeTooMany  = 429
)

// ErrSlackBudgetDenied is returned, without calling Slack, when the admission budget refuses a
// write. Callers decide whether to fall back (an ephemeral) or just log.
var ErrSlackBudgetDenied = errors.New("slack: write denied by the admission budget")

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

type methodBudget struct {
	tokens    float64
	last      time.Time
	notBefore time.Time
}

// SlackBudget is a process-wide, method-keyed admission budget with TryAdmit semantics: nobody
// waits and nothing is reserved. A method that was never registered is unbudgeted, so a later
// method opts in by being registered here.
type SlackBudget struct {
	mu      sync.Mutex
	now     func() time.Time
	methods map[string]*methodBudget
}

// NewSlackBudget builds the production budget: chat.update only, capacity 40, refill 40/minute,
// starting full.
func NewSlackBudget() *SlackBudget { return newSlackBudget(nil) }

// newSlackBudget is NewSlackBudget with an injectable clock (nil = wall clock).
func newSlackBudget(now func() time.Time) *SlackBudget {
	if now == nil {
		now = time.Now
	}
	b := &SlackBudget{now: now, methods: map[string]*methodBudget{}}
	b.methods[MethodChatUpdate] = &methodBudget{tokens: budgetCapacity, last: now()}
	return b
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
	if !ok {
		return true
	}
	now := b.now()
	if elapsed := now.Sub(m.last); elapsed > 0 {
		m.tokens += elapsed.Seconds() * budgetRefillPerSec
		if m.tokens > budgetCapacity {
			m.tokens = budgetCapacity
		}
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

// Observe feeds a Slack call result back: a 429 (slack.RateLimitedError, or a
// slack.StatusCodeError with Code 429) sets the method's notBefore so every admission until then
// is denied. Other errors are ignored.
func (b *SlackBudget) Observe(method string, err error) {
	if b == nil || err == nil {
		return
	}
	var wait time.Duration
	var rl *slack.RateLimitedError
	var sc slack.StatusCodeError
	var scp *slack.StatusCodeError
	switch {
	case errors.As(err, &rl):
		wait = rl.RetryAfter
		if wait <= 0 {
			wait = budgetDefaultRetry
		}
	case errors.As(err, &sc) && sc.Code == statusCodeTooMany,
		errors.As(err, &scp) && scp.Code == statusCodeTooMany:
		wait = budgetDefaultRetry
	default:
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
	if !ok {
		return time.Time{}
	}
	now := b.now()
	tokens := m.tokens
	if elapsed := now.Sub(m.last); elapsed > 0 {
		tokens = min(tokens+elapsed.Seconds()*budgetRefillPerSec, budgetCapacity)
	}
	at := now
	if need := prio.reserve() - tokens; need > 0 {
		at = now.Add(time.Duration(need / budgetRefillPerSec * float64(time.Second)))
	}
	if m.notBefore.After(at) {
		at = m.notBefore
	}
	return at
}
