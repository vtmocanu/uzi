package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

// The scheduled call-time pacer (PRD #4850 module 6, owner revision): readiness before the claim
// (ScheduledReady, records nothing) and the pacer that runs at the outbound call (paceCall, the only
// writer of the call-stamp log and the per-channel not-before). All on a fake clock with an injected
// sleeper; nothing here sleeps for real.

// paceEnv is a budget on a fake clock whose sleeper advances that clock.
type paceEnv struct {
	b      *SlackBudget
	c      *budgetClock
	mu     sync.Mutex
	sleeps []time.Duration
}

func newPaceEnv() *paceEnv {
	b, c := newTestBudget()
	e := &paceEnv{b: b, c: c}
	b.sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.mu.Lock()
		e.sleeps = append(e.sleeps, d)
		e.mu.Unlock()
		c.advance(d)
		return nil
	}
	return e
}

func (e *paceEnv) sleepCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.sleeps)
}

// paceRec is one paced call: the instant its request was made and the instant it returned.
type paceRec struct {
	ch         string
	start, ret time.Time
}

// pace runs one paced call whose Slack request takes `took` on the fake clock.
func (e *paceEnv) pace(ctx context.Context, ch string, prio Priority, took time.Duration) (paceRec, error) {
	rec := paceRec{ch: ch}
	err := e.b.paceCall(ctx, ch, prio, func() error {
		rec.start = e.c.now()
		e.c.advance(took)
		rec.ret = e.c.now()
		return nil
	})
	return rec, err
}

// offer is what the drain does for a due owner: ask for readiness, wait out the reported instant
// while not ready, then post.
func (e *paceEnv) offer(t *testing.T, ch string, prio Priority, took time.Duration) paceRec {
	t.Helper()
	for {
		ready, at := e.b.ScheduledReady(ch, prio, 1)
		if ready {
			break
		}
		if !at.After(e.c.now()) {
			t.Fatalf("not ready but the ready instant %v is not after now %v", at, e.c.now())
		}
		e.c.advance(at.Sub(e.c.now()))
	}
	rec, err := e.pace(WithScheduledPacing(context.Background()), ch, prio, took)
	if err != nil {
		t.Fatalf("ScheduledReady said ready, the pacer refused: %v", err)
	}
	return rec
}

// lcg is a deterministic pseudo-random source (no math/rand: the sequence is part of the test).
type lcg struct{ s int64 }

func (l *lcg) n(m int64) int64 {
	l.s = (l.s*1103515245 + 12345) & 0x7fffffff
	return (l.s >> 8) % m
}

// maxInWindow is the largest number of the (ascending) instants that fall in any half-open window
// [x, x+60s) opened at one of them.
func maxInWindow(at []time.Time) int {
	most := 0
	for i := range at {
		n := 0
		for j := i; j < len(at) && at[j].Before(at[i].Add(60*time.Second)); j++ {
			n++
		}
		most = max(most, n)
	}
	return most
}

// fill stamps n scheduled calls, one per channel, `step` apart on the fake clock.
func (e *paceEnv) fill(t *testing.T, n int, step time.Duration) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := e.pace(context.Background(), fmt.Sprintf("W%d", i), PriorityDecision, 0); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
		e.c.advance(step)
	}
}

// chat.postMessage is registered hold-only: its Retry-After is recorded, but it has no bucket, so
// Admit and NextAdmit keep treating it as unbudgeted.
func TestBudgetPostMessageIsHoldOnly(t *testing.T) {
	b, c := newTestBudget()
	for i := 0; i < 100; i++ {
		if !b.Admit(MethodChatPostMessage, PriorityTelemetry) {
			t.Fatalf("admission %d denied: chat.postMessage has no token bucket", i)
		}
	}
	if !b.NextAdmit(MethodChatPostMessage, PriorityTelemetry).IsZero() {
		t.Fatal("chat.postMessage has no admission time")
	}

	b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 7 * time.Second})
	if !b.Admit(MethodChatPostMessage, PriorityDecision) {
		t.Fatal("a recorded hold must not turn Admit into a gate for chat.postMessage")
	}
	if !b.NextAdmit(MethodChatPostMessage, PriorityDecision).IsZero() {
		t.Fatal("a recorded hold must not give chat.postMessage an admission time")
	}
	ready, at := b.ScheduledReady("C1", PriorityDecision, 1)
	if ready || !at.Equal(c.now().Add(7*time.Second)) {
		t.Fatalf("the recorded Retry-After holds scheduled posts for 7s: ready=%v at=%v (now %v)", ready, at, c.now())
	}
	c.advance(7*time.Second - time.Millisecond)
	if ready, _ := b.ScheduledReady("C1", PriorityDecision, 1); ready {
		t.Fatal("still held 1ms before the Retry-After ends")
	}
	c.advance(time.Millisecond)
	if ready, _ := b.ScheduledReady("C1", PriorityDecision, 1); !ready {
		t.Fatal("ready once the Retry-After ended")
	}

	// A bare 429 with no Retry-After header holds for the default 30 s.
	b.Observe(MethodChatPostMessage, slack.StatusCodeError{Code: 429, Status: "429 Too Many Requests"})
	if ready, at := b.ScheduledReady("C1", PriorityDecision, 1); ready || !at.Equal(c.now().Add(30*time.Second)) {
		t.Fatalf("a bare 429 holds for 30s: ready=%v at=%v", ready, at)
	}

	// The hold belongs to chat.postMessage alone.
	if !b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("a chat.postMessage hold closed the chat.update bucket")
	}
	// Other errors record nothing.
	b2, _ := newTestBudget()
	b2.Observe(MethodChatPostMessage, errors.New("boom"))
	b2.Observe(MethodChatPostMessage, slack.StatusCodeError{Code: 500})
	if ready, _ := b2.ScheduledReady("C1", PriorityDecision, 1); !ready {
		t.Fatal("a non-429 error held chat.postMessage")
	}
}

// ScheduledReady, rolling window: with c stamps in the last 60 s there are 30-c free slots and a
// burst of n at a priority needs n + reserve - 1 of them (reserves: telemetry 10, status 5,
// terminal 2, decision 1).
func TestScheduledReadyWindowRoomAndReserves(t *testing.T) {
	e := newPaceEnv()
	e.fill(t, 20, 0) // free = 10
	for _, tc := range []struct {
		prio  Priority
		n     int
		ready bool
	}{
		{PriorityTelemetry, 1, true}, // needs 10 free
		{PriorityTelemetry, 2, false},
		{PriorityStatus, 6, true}, // needs 10
		{PriorityStatus, 7, false},
		{PriorityTerminal, 9, true}, // needs 10
		{PriorityTerminal, 10, false},
		{PriorityDecision, 10, true}, // just the 10 it posts
		{PriorityDecision, 11, false},
		{PriorityDecision, 0, true}, // n below 1 reads as 1
	} {
		ready, at := e.b.ScheduledReady("fresh", tc.prio, tc.n)
		if ready != tc.ready {
			t.Errorf("prio=%d n=%d: ready=%v want %v (at %v)", tc.prio, tc.n, ready, tc.ready, at)
		}
		if !tc.ready && !at.After(e.c.now()) {
			t.Errorf("prio=%d n=%d: not ready but at %v is not after now", tc.prio, tc.n, at)
		}
		if tc.ready && !at.Equal(e.c.now()) {
			t.Errorf("prio=%d n=%d: ready but at %v is not now", tc.prio, tc.n, at)
		}
	}
}

// It reports when room appears: the instant the oldest stamps that must go have aged 60 s.
func TestScheduledReadyNamesWhenTheWindowHasRoom(t *testing.T) {
	e := newPaceEnv()
	t0 := e.c.now()
	e.fill(t, 20, time.Second) // stamps at t0, t0+1s .. t0+19s; now t0+20s; free 10
	ready, at := e.b.ScheduledReady("fresh", PriorityDecision, 12)
	// 12 needs 2 more free: the first two stamps must expire; the second expires at t0+1s+60s.
	if ready || !at.Equal(t0.Add(61*time.Second)) {
		t.Fatalf("n=12: ready=%v at=%v, want not ready until %v", ready, at, t0.Add(61*time.Second))
	}
	e.c.advance(at.Sub(e.c.now()) - time.Nanosecond)
	if ready, _ := e.b.ScheduledReady("fresh", PriorityDecision, 12); ready {
		t.Fatal("ready 1ns before the named instant")
	}
	e.c.advance(time.Nanosecond)
	if ready, _ := e.b.ScheduledReady("fresh", PriorityDecision, 12); !ready {
		t.Fatal("not ready at the named instant")
	}
	// A stamp exactly 60 s old no longer counts.
	e2 := newPaceEnv()
	e2.fill(t, 30, 0)
	if ready, _ := e2.b.ScheduledReady("fresh", PriorityDecision, 1); ready {
		t.Fatal("a full window has no room")
	}
	e2.c.advance(60*time.Second - time.Nanosecond)
	if ready, _ := e2.b.ScheduledReady("fresh", PriorityDecision, 1); ready {
		t.Fatal("stamps 59.999999999s old still count")
	}
	e2.c.advance(time.Nanosecond)
	if ready, _ := e2.b.ScheduledReady("fresh", PriorityDecision, 30); !ready {
		t.Fatal("stamps 60s old must have expired")
	}
}

// ScheduledReady is non-consuming: asking any number of times changes nothing.
func TestScheduledReadyRecordsNothing(t *testing.T) {
	e := newPaceEnv()
	for i := 0; i < 100; i++ {
		if ready, _ := e.b.ScheduledReady("C1", PriorityTelemetry, 5); !ready {
			t.Fatalf("ask %d: not ready on an empty window", i)
		}
	}
	// If readiness stamped, 100 asks of 5 would have filled the window.
	if ready, _ := e.b.ScheduledReady("C1", PriorityDecision, 30); !ready {
		t.Fatal("readiness consumed window room")
	}
	rec, err := e.pace(context.Background(), "C1", PriorityDecision, 0)
	if err != nil || !rec.start.Equal(e.c.now()) || e.sleepCount() != 0 {
		t.Fatalf("readiness left a not-before behind: %v start=%v sleeps=%d", err, rec.start, e.sleepCount())
	}
}

// The channel not-before: ready while it is at most one second away (the pacer waits that out
// itself), not ready beyond that, and the gap comes from the previous call's return.
func TestScheduledReadyChannelNotBefore(t *testing.T) {
	e := newPaceEnv()
	t0 := e.c.now()
	if _, err := e.pace(context.Background(), "D1", PriorityDecision, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// The call returned at t0+0.5s, so D1 may be written again from t0+1.5s: one second away.
	ready, at := e.b.ScheduledReady("D1", PriorityDecision, 1)
	if !ready || !at.Equal(t0.Add(500*time.Millisecond)) {
		t.Fatalf("a not-before one second away is ready now: ready=%v at=%v", ready, at)
	}
	// If the clock steps back 0.5 s the not-before is 1.5 s away: not ready until it is within 1 s.
	e.c.advance(-500 * time.Millisecond)
	ready, at = e.b.ScheduledReady("D1", PriorityDecision, 1)
	if ready || !at.Equal(t0.Add(500*time.Millisecond)) {
		t.Fatalf("a not-before 1.5s away is not ready: ready=%v at=%v", ready, at)
	}
	if ready, _ := e.b.ScheduledReady("another", PriorityDecision, 1); !ready {
		t.Fatal("a not-before is per channel")
	}
}

// A slow post followed by a fast post to the same channel: the second request is made at least one
// second after the first RETURNED, not after it started or after it was admitted.
func TestPaceStartsOneSecondAfterThePreviousCallReturned(t *testing.T) {
	e := newPaceEnv()
	ctx := WithScheduledPacing(context.Background())
	slow, err := e.pace(ctx, "D1", PriorityDecision, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := e.pace(ctx, "D1", PriorityDecision, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := fast.start.Sub(slow.ret); got != time.Second {
		t.Fatalf("the second request started %v after the first returned, want 1s", got)
	}
	// A different channel is not delayed by it.
	other, err := e.pace(ctx, "D2", PriorityDecision, 0)
	if err != nil || !other.start.Equal(fast.ret) {
		t.Fatalf("another channel was delayed: %v (start %v, previous return %v)", err, other.start, fast.ret)
	}
	if ScheduledPaceRefused(ctx) {
		t.Fatal("no call was refused")
	}
}

// The pacer stamps even when the call fails: a failed request may still have reached Slack.
func TestPaceStampsAFailedCall(t *testing.T) {
	e := newPaceEnv()
	t0 := e.c.now()
	boom := errors.New("boom")
	if err := e.b.paceCall(context.Background(), "D1", PriorityDecision, func() error {
		e.c.advance(300 * time.Millisecond)
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	rec, err := e.pace(context.Background(), "D1", PriorityDecision, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The failed call returned at t0+0.3s, so the channel is free again from t0+1.3s.
	if got := rec.start.Sub(t0); got != 1300*time.Millisecond {
		t.Fatalf("the next request started at t0+%v, want t0+1.3s", got)
	}
}

// A burst of owners with varied claim/render delays and call durations, posts to one channel twice
// (a gate pair) and priorities mixed: no rolling 60 s window holds more than 30 request instants,
// and consecutive requests to a channel are at least a second after the previous one returned.
func TestPaceBurstHoldsTheWindowAndTheChannelGap(t *testing.T) {
	e := newPaceEnv()
	r := &lcg{s: 7}
	var recs []paceRec
	for i := 0; i < 90; i++ {
		// The owner's claim and render take time; every channel is posted to twice in a row (a gate
		// pair); the first 60 posts are decisions and saturate the window, telemetry is mixed in after.
		e.c.advance(time.Duration(r.n(300)) * time.Millisecond)
		ch := fmt.Sprintf("D%d", i/2)
		prio := PriorityDecision
		if i >= 60 && i%3 == 0 {
			prio = PriorityTelemetry
		}
		recs = append(recs, e.offer(t, ch, prio, time.Duration(50+r.n(400))*time.Millisecond))
	}
	var starts []time.Time
	lastReturn := map[string]time.Time{}
	for _, rec := range recs {
		starts = append(starts, rec.start)
		if prev, ok := lastReturn[rec.ch]; ok && rec.start.Sub(prev) < time.Second {
			t.Fatalf("channel %s: request %v after the previous returned, want >= 1s", rec.ch, rec.start.Sub(prev))
		}
		lastReturn[rec.ch] = rec.ret
	}
	if got := maxInWindow(starts); got != 30 {
		t.Fatalf("busiest 60s window held %d request instants, want exactly the cap of 30 (the burst must reach it and never pass it)", got)
	}
	if e.sleepCount() == 0 {
		t.Fatal("the pacer never waited: the burst did not exercise the channel gap")
	}
}

// A burst of the lowest priority keeps the reserve: telemetry stops at 21 request instants per 60 s
// (it needs 10 free slots of the 30 when it is made, so at most 20 stamps precede the 21st).
func TestPaceLowestPriorityKeepsItsReserve(t *testing.T) {
	e := newPaceEnv()
	var starts []time.Time
	for i := 0; i < 60; i++ {
		starts = append(starts, e.offer(t, fmt.Sprintf("D%d", i), PriorityTelemetry, 100*time.Millisecond).start)
	}
	if got := maxInWindow(starts); got != 21 {
		t.Fatalf("telemetry-only burst: busiest window held %d, want 21 (30 - reserve 10 + 1)", got)
	}
	// A decision can still use the reserve that telemetry left.
	e2 := newPaceEnv()
	for i := 0; i < 21; i++ {
		e2.offer(t, fmt.Sprintf("D%d", i), PriorityTelemetry, 0)
	}
	if ready, _ := e2.b.ScheduledReady("x", PriorityTelemetry, 1); ready {
		t.Fatal("telemetry must be out of room")
	}
	if ready, _ := e2.b.ScheduledReady("x", PriorityDecision, 9); !ready {
		t.Fatal("a decision burst of 9 must fit the reserve")
	}
}

// A Retry-After seen between readiness and the call: the pacer refuses, never calls, and the ctx
// slot says so. The refusal is not a stamp: the window is as it was.
func TestPaceRefusesUnderARetryAfterThatLandedAfterReadiness(t *testing.T) {
	e := newPaceEnv()
	ctx := WithScheduledPacing(context.Background())
	if ready, _ := e.b.ScheduledReady("D1", PriorityDecision, 1); !ready {
		t.Fatal("setup: not ready")
	}
	e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 20 * time.Second})
	called := false
	err := e.b.paceCall(ctx, "D1", PriorityDecision, func() error { called = true; return nil })
	if !errors.Is(err, ErrScheduledPaceRefused) {
		t.Fatalf("err = %v, want ErrScheduledPaceRefused", err)
	}
	if called {
		t.Fatal("the call was made under a Retry-After hold")
	}
	if !ScheduledPaceRefused(ctx) {
		t.Fatal("the ctx refusal slot was not set")
	}
	if e.sleepCount() != 0 {
		t.Fatal("a hold is refused, never waited out")
	}
	e.c.advance(20 * time.Second)
	if ready, _ := e.b.ScheduledReady("D1", PriorityDecision, 30); !ready {
		t.Fatal("the refusal left a stamp or a not-before behind")
	}
	// A context that was never marked has no slot and no panic.
	if ScheduledPaceRefused(context.Background()) {
		t.Fatal("an unmarked ctx reports a refusal")
	}
}

// A context that ends during a wait: refused (not called) and the error also carries the ctx error.
func TestPaceContextEndedDuringAWaitIsARefusal(t *testing.T) {
	e := newPaceEnv()
	if _, err := e.pace(context.Background(), "D1", PriorityDecision, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(WithScheduledPacing(context.Background()))
	defer cancel()
	e.b.sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }
	called := false
	err := e.b.paceCall(ctx, "D1", PriorityDecision, func() error { called = true; return nil })
	if !errors.Is(err, ErrScheduledPaceRefused) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a refusal that is also context.Canceled", err)
	}
	if called {
		t.Fatal("the call was made after the context ended")
	}
	if !ScheduledPaceRefused(ctx) {
		t.Fatal("the ctx refusal slot was not set")
	}
	// Nothing was stamped by the refusal: one stamp from the setup call, so 29 fit and 30 do not.
	if ready, _ := e.b.ScheduledReady("fresh", PriorityDecision, 29); !ready {
		t.Fatal("the refused call took window room")
	}
	if ready, _ := e.b.ScheduledReady("fresh", PriorityDecision, 30); ready {
		t.Fatal("expected exactly one stamp (the setup call)")
	}

	// Ended before the pacer started: also a refusal, and a deadline reads the same.
	dctx, dcancel := context.WithTimeout(WithScheduledPacing(context.Background()), -time.Second)
	defer dcancel()
	err = e.b.paceCall(dctx, "D9", PriorityDecision, func() error { called = true; return nil })
	if !errors.Is(err, ErrScheduledPaceRefused) || !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("expired ctx: err=%v called=%v", err, called)
	}
}

// Window room that appears within a second is waited for; later than that is a refusal.
func TestPaceWaitsForWindowRoomOnlyWithinASecond(t *testing.T) {
	e := newPaceEnv()
	t0 := e.c.now()
	e.fill(t, 30, 0) // 30 stamps at t0, window full until t0+60s

	e.c.advance(59*time.Second + 500*time.Millisecond)
	rec, err := e.pace(WithScheduledPacing(context.Background()), "late", PriorityDecision, 0)
	if err != nil {
		t.Fatalf("room appears in 0.5s, the pacer must wait: %v", err)
	}
	if !rec.start.Equal(t0.Add(60*time.Second)) || e.sleepCount() != 1 || e.sleeps[0] != 500*time.Millisecond {
		t.Fatalf("start %v sleeps %v, want one 500ms wait and a start at t0+60s", rec.start.Sub(t0), e.sleeps)
	}

	e3 := newPaceEnv()
	e3.fill(t, 30, 0)
	e3.c.advance(58 * time.Second) // room in 2s
	ctx := WithScheduledPacing(context.Background())
	called := false
	err = e3.b.paceCall(ctx, "late", PriorityDecision, func() error { called = true; return nil })
	if !errors.Is(err, ErrScheduledPaceRefused) || called || !ScheduledPaceRefused(ctx) || e3.sleepCount() != 0 {
		t.Fatalf("room in 2s must be refused without waiting: err=%v called=%v sleeps=%d", err, called, e3.sleepCount())
	}
}

// A sleeper that returns without time passing cannot loop the pacer: it refuses after a bounded
// number of re-checks.
func TestPaceBoundsItsWaits(t *testing.T) {
	e := newPaceEnv()
	e.fill(t, 30, 0)
	e.c.advance(59*time.Second + 500*time.Millisecond)
	var sleeps int
	e.b.sleep = func(context.Context, time.Duration) error { sleeps++; return nil } // never advances
	called := false
	err := e.b.paceCall(WithScheduledPacing(context.Background()), "x", PriorityDecision, func() error { called = true; return nil })
	if !errors.Is(err, ErrScheduledPaceRefused) || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
	if sleeps == 0 || sleeps > 8 {
		t.Fatalf("sleeper called %d times", sleeps)
	}
}

// A channel not-before further than a second away (the clock stepped back) is refused, not waited.
func TestPaceRefusesAChannelNotBeforeFurtherThanASecond(t *testing.T) {
	e := newPaceEnv()
	if _, err := e.pace(context.Background(), "D1", PriorityDecision, 0); err != nil {
		t.Fatal(err)
	}
	e.c.advance(-time.Second) // not-before is now 2s away
	called := false
	err := e.b.paceCall(WithScheduledPacing(context.Background()), "D1", PriorityDecision, func() error { called = true; return nil })
	if !errors.Is(err, ErrScheduledPaceRefused) || called || e.sleepCount() != 0 {
		t.Fatalf("err=%v called=%v sleeps=%d", err, called, e.sleepCount())
	}
}

// Concurrent paced calls serialize: while the first call is parked inside its own call the pacer's
// mutex is held, so a second paced call, to another channel and so with nothing to wait for, cannot
// enter its call, and does once the first has returned. The first call parks on a channel and the
// discriminating check is TryLock on the pace mutex while it is parked (a pacer that released the
// mutex before the call would let it succeed), so nothing here waits on real time for an outcome.
func TestPaceSerializesConcurrentCalls(t *testing.T) {
	e := newPaceEnv()
	var firstInCall atomic.Bool
	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	secondEnteredDuringFirst := make(chan bool, 1)
	go func() {
		firstDone <- e.b.paceCall(context.Background(), "D1", PriorityDecision, func() error {
			firstInCall.Store(true)
			close(entered)
			<-release
			firstInCall.Store(false)
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first paced call never entered its call")
	}
	if e.b.paceMu.TryLock() {
		e.b.paceMu.Unlock()
		t.Fatal("the pace mutex is free while the first paced call is inside its call")
	}
	go func() {
		secondDone <- e.b.paceCall(context.Background(), "D2", PriorityDecision, func() error {
			secondEnteredDuringFirst <- firstInCall.Load()
			return nil
		})
	}()
	close(release)
	select {
	case during := <-secondEnteredDuringFirst:
		if during {
			t.Fatal("the second paced call entered its call while the first was still in flight")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second paced call never ran after the first returned")
	}
	for i, done := range []chan error{firstDone, secondDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("call %d: %v", i+1, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("call %d never returned", i+1)
		}
	}
	if !e.b.paceMu.TryLock() {
		t.Fatal("the pace mutex is still held after both calls returned")
	}
	e.b.paceMu.Unlock()
}

// A nil budget is unlimited: no pacing, no refusal.
func TestPaceNilBudgetCallsThrough(t *testing.T) {
	var b *SlackBudget
	called := false
	if err := b.paceCall(context.Background(), "D1", PriorityTelemetry, func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("err=%v called=%v", err, called)
	}
	if ready, _ := b.ScheduledReady("D1", PriorityTelemetry, 5); !ready {
		t.Fatal("a nil budget is always ready")
	}
}

// pacedSlack is a stub Slack server on the fake clock: it records the instant each chat.postMessage
// was received, then spends `serve` of fake time on it before answering.
type pacedSlack struct {
	e     *paceEnv
	serve time.Duration
	srv   *httptest.Server
	mu    sync.Mutex
	recv  []paceRec // start = receipt instant, ret = the instant the answer went out
}

func newPacedSlack(t *testing.T, e *paceEnv, serve time.Duration) *pacedSlack {
	t.Helper()
	s := &pacedSlack{e: e, serve: serve}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rec := paceRec{ch: r.PostForm.Get("channel"), start: e.c.now()}
		e.c.advance(s.serve)
		rec.ret = e.c.now()
		s.mu.Lock()
		s.recv = append(s.recv, rec)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"channel":"C1","ts":"1.2"}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *pacedSlack) received() []paceRec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]paceRec(nil), s.recv...)
}

// poster builds the production poster against the stub; the token read costs `tokenDelay` of fake
// time (it runs before the pacer, as in production).
func (s *pacedSlack) poster(tokenDelay func() time.Duration) *slackPoster {
	p := NewPoster(func(context.Context) (string, error) {
		s.e.c.advance(tokenDelay())
		return "xoxb-test", nil
	}, s.srv.Client(), s.e.b).(*slackPoster)
	p.apiURL = s.srv.URL
	return p
}

// Through the real poster and a stub server that records server-side receipt instants on the fake
// clock: consecutive posts to the same channel, two marked PostBlocks and then two PostScheduled,
// each reach the server exactly a second after the previous one was answered, although the server
// spends 500ms on each and every token read costs 300ms. Exactly, because the pacer stamps at the
// call's return and sits immediately before the request, after the token read: a pacer ahead of the
// token read would put the request the token read's 300ms later than that.
func TestPosterPacesAtTheCallAgainstTheServersInstants(t *testing.T) {
	e := newPaceEnv()
	s := newPacedSlack(t, e, 500*time.Millisecond)
	p := s.poster(func() time.Duration { return 300 * time.Millisecond })
	ctx := WithScheduledPacing(context.Background())
	if _, err := p.PostBlocks(ctx, "D1", "", "first", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PostBlocks(ctx, "D1", "", "second", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PostScheduled(ctx, "D1", "third", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PostScheduled(context.Background(), "D1", "fourth", nil); err != nil {
		t.Fatal(err)
	}
	got := s.received()
	if len(got) != 4 {
		t.Fatalf("server received %d posts", len(got))
	}
	for i := 1; i < len(got); i++ {
		if gap := got[i].start.Sub(got[i-1].ret); gap != time.Second {
			t.Errorf("post %d reached the server %v after the previous was answered, want 1s", i, gap)
		}
	}
}

// Many owners, varied token-read delays and server latencies, gate pairs posting twice to one
// channel, and a mix of Post/PostBlocks under the pacing mark and PostScheduled: the SERVER's
// receipt instants never put more than 30 posts in a rolling 60 s and keep each channel's posts
// apart by the previous post's service time plus a second.
func TestPosterBurstServerSideInstantsObeyBothLimits(t *testing.T) {
	e := newPaceEnv()
	s := newPacedSlack(t, e, 300*time.Millisecond)
	r := &lcg{s: 3}
	p := s.poster(func() time.Duration { return time.Duration(r.n(1500)) * time.Millisecond })
	const posts = 80
	for i := 0; i < posts; i++ {
		ch := fmt.Sprintf("D%d", i%50)
		for {
			ready, at := p.ScheduledReady(ch, PriorityDecision, 1)
			if ready {
				break
			}
			e.c.advance(at.Sub(e.c.now()))
		}
		ctx := WithScheduledPacing(context.Background())
		var err error
		switch i % 3 {
		case 0:
			_, err = p.PostBlocks(ctx, ch, "", "x", nil)
		case 1:
			_, err = p.Post(ctx, ch, "1.1", "x")
		default:
			_, err = p.PostScheduled(ctx, ch, "x", nil)
		}
		if err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	got := s.received()
	if len(got) != posts {
		t.Fatalf("server received %d of %d posts", len(got), posts)
	}
	var starts []time.Time
	last := map[string]paceRec{}
	for _, g := range got {
		starts = append(starts, g.start)
		if prev, ok := last[g.ch]; ok && g.start.Sub(prev.ret) < time.Second {
			t.Fatalf("channel %s: received %v after the previous post was answered, want >= 1s", g.ch, g.start.Sub(prev.ret))
		}
		last[g.ch] = g
	}
	if got := maxInWindow(starts); got != 30 {
		t.Fatalf("busiest 60s window at the server held %d posts, want exactly the cap of 30", got)
	}
}

// Ordinary posts (no pacing mark) are never delayed, stamped or gated, even with the window full
// and a Retry-After held; a marked post in the same state is refused without reaching the server.
func TestPosterUnmarkedPostsAreNeverPaced(t *testing.T) {
	e := newPaceEnv()
	s := newPacedSlack(t, e, 0)
	p := s.poster(func() time.Duration { return 0 })
	for i := 0; i < 40; i++ {
		if _, err := p.PostBlocks(context.Background(), "D1", "", "x", nil); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
		if _, err := p.Post(context.Background(), "D1", "", "x"); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	if e.sleepCount() != 0 {
		t.Fatalf("an unmarked post waited %d times", e.sleepCount())
	}
	if ready, _ := p.ScheduledReady("D1", PriorityDecision, 30); !ready {
		t.Fatal("an unmarked post was stamped")
	}
	if got := len(s.received()); got != 80 {
		t.Fatalf("server received %d of 80 posts", got)
	}

	// Under a Retry-After: ordinary posts still go out, marked ones are refused.
	e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: time.Minute})
	if _, err := p.PostBlocks(context.Background(), "D1", "", "x", nil); err != nil {
		t.Fatalf("an unmarked post must not be gated by the hold: %v", err)
	}
	ctx := WithScheduledPacing(context.Background())
	if _, err := p.PostBlocks(ctx, "D1", "", "x", nil); !errors.Is(err, ErrScheduledPaceRefused) {
		t.Fatalf("marked post under a hold: %v", err)
	}
	if !ScheduledPaceRefused(ctx) {
		t.Fatal("the refusal slot was not set")
	}
	if got := len(s.received()); got != 81 {
		t.Fatalf("a refused post reached the server: %d received", got)
	}
}

// A postMessage 429 seen on an ordinary post becomes a hold: nothing is gated for the ordinary
// caller, and the next scheduled call is refused before any request.
func TestPosterObservesPostMessage429AsAHold(t *testing.T) {
	e := newPaceEnv()
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	p := NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil }, srv.Client(), e.b).(*slackPoster)
	p.apiURL = srv.URL

	var rl *slack.RateLimitedError
	if _, err := p.PostBlocks(context.Background(), "D1", "", "x", nil); !errors.As(err, &rl) {
		t.Fatalf("err = %v, want the slack rate limit", err)
	}
	if ready, at := p.ScheduledReady("D1", PriorityDecision, 1); ready || !at.Equal(e.c.now().Add(20*time.Second)) {
		t.Fatalf("an ordinary post's 429 must hold scheduled posts: ready=%v at=%v", ready, at)
	}
	ctx := WithScheduledPacing(context.Background())
	if _, err := p.Post(ctx, "D1", "", "x"); !errors.Is(err, ErrScheduledPaceRefused) {
		t.Fatalf("err = %v", err)
	}
	if got := posts.Load(); got != 1 {
		t.Fatalf("server got %d posts, want only the first", got)
	}
}
