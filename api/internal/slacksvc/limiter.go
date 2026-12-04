package slacksvc

import (
	"sync"
	"time"
)

const (
	// inboundWindow/inboundMax bound how many inbound events one Slack user can
	// drive per window (flood protection); excess is dropped silently.
	inboundWindow = time.Minute
	inboundMax    = 20
)

// Limiter is the per-Slack-user fixed-window flood limiter shared by every inbound
// Slack surface that draws on one budget: the Replier's thread replies and the
// interactive path's question actions, modal opens, view submissions and live run
// card presses. A window opens at a user's first event and resets one window later.
// State is pruned on every call, so the map stays bounded by the live event rate.
// Safe for concurrent use.
type Limiter struct {
	mu      sync.Mutex
	windows map[string]*floodWindow
	now     func() time.Time // injectable clock; nil means time.Now
}

type floodWindow struct {
	count int
	reset time.Time
}

// NewLimiter builds a Limiter with the standard budget (20 events per minute).
func NewLimiter() *Limiter {
	return &Limiter{windows: make(map[string]*floodWindow)}
}

// Allow reports whether slackID is within its per-window event budget, recording
// the hit. Over-budget events return false and the caller drops them.
func (l *Limiter) Allow(slackID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	t := now()
	for k, w := range l.windows {
		if t.After(w.reset) {
			delete(l.windows, k)
		}
	}
	w := l.windows[slackID]
	if w == nil {
		l.windows[slackID] = &floodWindow{count: 1, reset: t.Add(inboundWindow)}
		return true
	}
	w.count++
	return w.count <= inboundMax
}
