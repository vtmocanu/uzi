package slacksvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Call-time pacing of the scheduler's posts (PRD #4850 module 7, owner revision), through the notifier:
// every fake request takes 0.5 s on the fake clock between the instant it is made and the instant it
// returns, the store and the token read advance the clock too, and the assertions are on the recorded
// request instants. The pacer is the real one (paceCall) running inside the fake poster exactly where
// the production poster runs it: after the token read, immediately before the request.

// A gate pair whose plan has a slow token read and whose card is fast: the card starts at least a
// second after the plan RETURNED, and the summary after the card. Stamping at readiness, before the
// token read or at the request's start puts the card (or the summary) inside that second.
func TestSchedulerPacingGatePairAndSummaryStartASecondAfterThePreviousReturn(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(true), now: quietInside, took: 500 * time.Millisecond})
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()
	blocks := 0
	e.sp.tokenDelay = func(kind string) time.Duration {
		if kind == "blocks" {
			blocks++
			if blocks == 1 {
				return 1500 * time.Millisecond // the plan's token read is slow, the card's is not
			}
		}
		return 0
	}
	e.tick()

	reqs := e.sp.requests("")
	if len(reqs) != 3 || reqs[0].kind != "blocks" || reqs[1].kind != "blocks" || reqs[2].kind != "summary" {
		t.Fatalf("requests = %+v, want the plan, the card and the summary", reqs)
	}
	for i := 1; i < len(reqs); i++ {
		if gap := reqs[i].start.Sub(reqs[i-1].ret); gap < time.Second {
			t.Fatalf("request %d started %v after request %d returned, want at least 1s", i, gap, i-1)
		}
	}
	if len(e.b.stamps) != 3 {
		t.Fatalf("every scheduled request is counted: %d stamps", len(e.b.stamps))
	}
}

// A decision after a slow summary (3 s in the claim, 2 s in the render): its plan starts a second after
// the summary returned, however long the claim and the render took before the request.
func TestSchedulerPacingDecisionAfterASlowSummaryWaitsASecondFromItsReturn(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(true), now: quietInside, took: 500 * time.Millisecond})
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()
	e.sp.blocksErr = func(c blockCall) error { // the gate card fails, so the decision stays pending
		if len(c.actionIDs) > 0 {
			return errors.New("channel_not_found")
		}
		return nil
	}
	e.fs.hooks["ClaimAndOwnSlackSend"] = func() { e.clock.advance(3 * time.Second) }
	e.fs.hooks["ListSlackOwnedItems"] = func() { e.clock.advance(2 * time.Second) }
	e.tick()
	sums := e.summaries()
	if len(sums) != 1 {
		t.Fatalf("summaries = %d, want 1", len(sums))
	}
	if slow := sums[0].start.Sub(e.sp.requests("blocks")[1].ret); slow < 5*time.Second {
		t.Fatalf("the summary's claim and render must have taken 5s: %v", slow)
	}

	// The decision is retried straight after: the same channel, the same owner.
	e.sp.blocksErr = nil
	delete(e.fs.hooks, "ClaimAndOwnSlackSend")
	delete(e.fs.hooks, "ListSlackOwnedItems")
	it := e.fs.item(e.key("gate") + ":2")
	// The retry pass honours the card failure's backoff; this test is about pacing from the summary's
	// return, not the backoff, so take the failure stamp away rather than move the clock past it.
	e.fs.mu.Lock()
	it.lastFailed = time.Time{}
	e.fs.mu.Unlock()
	row := store.ClaimPendingSlackDecisionsRow{
		ID: it.id, UserID: parityUser, RunID: pgtype.UUID{Bytes: e.id, Valid: true}, ItemKey: it.key,
		WindowEnd: tstzOrNull(quietWindowEnd), CreatedAt: tstzOrNull(it.created), AttemptedAt: tstzOrNull(it.attemptedAt), Attempts: it.attempts,
	}
	before := len(e.sp.requests(""))
	e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}})
	after := e.sp.requests("")
	if len(after) != before+2 {
		t.Fatalf("the retry must post the gate pair: %d new requests", len(after)-before)
	}
	if gap := after[before].start.Sub(sums[0].ret); gap < time.Second {
		t.Fatalf("the decision's plan started %v after the summary returned, want at least 1s", gap)
	}
	if gap := after[before+1].start.Sub(after[before].ret); gap < time.Second {
		t.Fatalf("the card started %v after the plan returned, want at least 1s", gap)
	}
	if it.decisionState != "anchored" {
		t.Fatalf("the retry must anchor the decision: %+v", it)
	}
}

// A burst of owners with varied claim, render and token delays, summaries and a gate re-post (which
// counts two): no rolling 60 s window holds more than 30 scheduled request instants and consecutive
// requests to one channel start at least a second after the previous one returned.
func TestSchedulerPacingBurstKeepsBothLimits(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(true), now: quietInside, took: 100 * time.Millisecond})
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	const owners = 45
	for i := 0; i < owners; i++ {
		e.fs.add(uuid.New(), uuid.Nil, "automation", "notif:"+uuid.NewString(), "judge_review", quietWindowEnd)
	}
	// Most owners are quick, one in four is slow in its claim, its render and its token read.
	l := &lcg{s: 20261201}
	vary := func(slow, quick int64) time.Duration {
		if l.n(4) == 0 {
			return time.Duration(slow) * time.Millisecond
		}
		return time.Duration(l.n(quick)) * time.Millisecond
	}
	e.fs.hooks["ClaimAndOwnSlackSend"] = func() { e.clock.advance(vary(3000, 300)) }
	e.fs.hooks["ListSlackOwnedItems"] = func() { e.clock.advance(vary(2000, 200)) }
	e.sp.tokenDelay = func(string) time.Duration { return vary(1500, 150) }
	e.afterWindow()
	e.tick()
	e.runTimers()

	reqs := e.sp.requests("")
	if want := owners + 1 + 2; len(reqs) != want {
		t.Fatalf("requests = %d, want %d (every summary and the gate pair)", len(reqs), want)
	}
	starts := make([]time.Time, 0, len(reqs))
	for i, r := range reqs {
		if !r.paced {
			t.Fatalf("request %d ran unpaced: %+v", i, r)
		}
		starts = append(starts, r.start)
		if i > 0 {
			if r.start.Before(reqs[i-1].start) {
				t.Fatalf("requests out of order at %d", i)
			}
			if gap := r.start.Sub(reqs[i-1].ret); gap < time.Second {
				t.Fatalf("request %d (%s) started %v after request %d returned, want at least 1s", i, r.kind, gap, i-1)
			}
		}
	}
	if most := maxInWindow(starts); most > 30 {
		t.Fatalf("a rolling 60s window holds %d scheduled requests, want at most 30", most)
	}
	if got := len(e.summaries()); got != owners+1 {
		t.Fatalf("summaries = %d", got)
	}
	if len(e.timers) == 0 {
		t.Fatal("the burst never met the window limit, so it proves nothing about it")
	}
}
