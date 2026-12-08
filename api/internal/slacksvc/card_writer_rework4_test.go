package slacksvc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"
)

// Fourth rework of PRD #4845 M3 module 4 (issue #4896): markNow clears the backoff before the signal,
// a stronger mark landing mid-write beats a stale budget admission time, and a due gate-close wake
// offers the reconcile directly.

// markNow must leave the entry due by the time the signal fires, or the writer the signal wakes may
// sleep until the old backoff.
func TestCardMarkNowEntryIsDueWhenTheWriterIsSignalled(t *testing.T) {
	w := newCardWriter(nil)
	now := time.Now()
	w.now = func() time.Time { return now }
	id := uuid.New()
	w.mark(id, PriorityStatus)
	w.mu.Lock()
	w.dirty[id].notBefore, w.dirty[id].fails = now.Add(time.Hour), 3
	w.mu.Unlock()

	var calls int
	var dueAtSignal bool
	w.signalHook = func() {
		calls++
		w.mu.Lock()
		defer w.mu.Unlock()
		e := w.dirty[id]
		dueAtSignal = e != nil && !e.notBefore.After(now) && !e.holdUntil.After(now)
	}
	w.markNow(id, PriorityStatus)
	w.signalHook = nil

	if calls != 1 {
		t.Fatalf("markNow must signal exactly once: %d", calls)
	}
	if !dueAtSignal {
		t.Fatal("the entry was still backed off when the writer was signalled")
	}
	if _, found, _ := w.pick(now); !found {
		t.Fatal("the entry must be due after markNow")
	}
}

// admissionRacePoster denies a root edit at status or telemetry priority as an exhausted budget does,
// and runs a hook from inside the denied write (a mark landing mid-write).
type admissionRacePoster struct {
	*cardPoster
	clk    *budgetClock
	root   string
	err    error
	during func()
	once   sync.Once
}

func (p *admissionRacePoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, blks []slack.Block) error {
	if ts == p.root {
		p.once.Do(func() {
			if p.during != nil {
				p.during()
			}
		})
		return p.err
	}
	return p.cardPoster.UpdateBlocks(ctx, ch, ts, fb, blks)
}

func (p *admissionRacePoster) NextAdmission(_ string, prio Priority) time.Time {
	if prio < PriorityDecision {
		return p.clk.now().Add(10 * time.Minute)
	}
	return p.clk.now()
}

// A telemetry pass the budget denied: a decision mark that lands mid-write may be admitted now, so
// the telemetry admission time must not hold the run back.
func TestCardDecisionMarkMidWriteBeatsTheTelemetryAdmissionTime(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	p := &admissionRacePoster{cardPoster: e.fp, clk: e.clk, root: e.row().RootTs, err: ErrSlackBudgetDenied}
	p.during = func() { e.n.cards.mark(e.id, PriorityDecision) }
	e.n.poster = p
	e.bumpNote("changed so the root needs an edit")
	e.telemetry()
	e.clk.advance(cardTelemetryFloor + time.Second)

	if processed, _ := e.n.cards.pass(context.Background()); !processed {
		t.Fatal("the telemetry pass must have been served")
	}
	if _, found, _ := e.n.cards.pick(e.clk.now()); !found {
		t.Fatal("a decision mark that landed mid-write must be due at once, not at the telemetry admission time")
	}
}

// Boundary: only a strictly higher mark drops the admission time. A telemetry mark that lands while
// a telemetry pass is denied by the budget leaves the run waiting for the telemetry admission time.
func TestCardSamePriorityMarkMidWriteKeepsTheAdmissionTime(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	p := &admissionRacePoster{cardPoster: e.fp, clk: e.clk, root: e.row().RootTs, err: ErrSlackBudgetDenied}
	p.during = func() { e.n.cards.mark(e.id, PriorityTelemetry) }
	e.n.poster = p
	e.bumpNote("changed so the root needs an edit")
	e.telemetry()
	e.clk.advance(cardTelemetryFloor + time.Second)

	if processed, _ := e.n.cards.pass(context.Background()); !processed {
		t.Fatal("the telemetry pass must have been served")
	}
	if _, found, _ := e.n.cards.pick(e.clk.now()); found {
		t.Fatal("a same-priority mark mid-write must not skip the budget's admission time")
	}
	// Past the telemetry floor (the denied attempt stamped the last write) but before the admission
	// time: only the admission time can still hold the run here.
	e.clk.advance(cardTelemetryFloor + time.Second)
	if _, found, _ := e.n.cards.pick(e.clk.now()); found {
		t.Fatal("due once the telemetry floor passed, before the admission time")
	}
	e.clk.advance(10*time.Minute + time.Second)
	if _, found, _ := e.n.cards.pick(e.clk.now()); !found {
		t.Fatal("the run must be due once the admission time has passed")
	}
}

// Control: a 429 defers every edit, a decision mark mid-write included.
func TestCardRateLimitStillDefersADecisionMarkedMidWrite(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	rl := &slack.RateLimitedError{RetryAfter: 30 * time.Second}
	p := &admissionRacePoster{cardPoster: e.fp, clk: e.clk, root: e.row().RootTs, err: rl}
	p.during = func() { e.n.cards.mark(e.id, PriorityDecision) }
	e.n.poster = p
	e.bumpNote("changed so the root needs an edit")
	e.telemetry()
	e.clk.advance(cardTelemetryFloor + time.Second)

	if processed, _ := e.n.cards.pass(context.Background()); !processed {
		t.Fatal("the telemetry pass must have been served")
	}
	if _, found, _ := e.n.cards.pick(e.clk.now()); found {
		t.Fatal("a 429 must still defer the run until its Retry-After")
	}
	e.clk.advance(31 * time.Second)
	if _, found, _ := e.n.cards.pick(e.clk.now()); !found {
		t.Fatal("the run must be due once the Retry-After has passed")
	}
}

// rootPrioPoster records the priority of every root edit.
type rootPrioPoster struct {
	*cardPoster
	root  string
	mu    sync.Mutex
	prios []Priority
}

func (p *rootPrioPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, blks []slack.Block) error {
	if ts == p.root {
		p.mu.Lock()
		p.prios = append(p.prios, slackPriority(ctx))
		p.mu.Unlock()
	}
	return p.cardPoster.UpdateBlocks(ctx, ch, ts, fb, blks)
}

func (e *writerCardEnv) gateCloseWakeAt() (time.Time, bool) {
	w := e.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, k := range w.wakes {
		if strings.HasPrefix(k.key, gateCloseWakePrefix) && k.run == e.id {
			return k.at, true
		}
	}
	return time.Time{}, false
}

// A woken gate close whose card pass fails on the root edit still closes the gate on the drain, with
// no retry of the card and no sweep: the due wake offers the reconcile directly.
func TestCardWokenGateCloseReconcilesWhenTheRootEditFails(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs, rootTs := e.row().GateTs.String, e.row().RootTs
	rp := &rootPrioPoster{cardPoster: e.fp, root: rootTs}
	e.n.poster = rp

	failGate, failRoot := true, false
	rootFails := 0
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if failGate && ts == gateTs {
			return errors.New("gate boom")
		}
		if failRoot && ts == rootTs {
			rootFails++
			return errors.New("root boom")
		}
		return nil
	}
	e.publish("running")
	e.settle()
	if !e.row().GateClosePending || !e.row().GateTs.Valid {
		t.Fatalf("the first close must have failed and stayed pending: %+v", e.row())
	}
	wakeAt, ok := e.gateCloseWakeAt()
	if !ok {
		t.Fatal("a gate-close wake must be pending")
	}

	failGate, failRoot = false, true
	e.bumpNote("changed while the close waited")
	closes := countCloses(e)
	rp.mu.Lock()
	rp.prios = nil
	rp.mu.Unlock()
	e.clk.advance(wakeAt.Sub(e.clk.now()) + time.Second)

	if processed, _ := e.n.cards.pass(context.Background()); !processed {
		t.Fatal("the woken run must be served")
	}
	if rootFails != 1 {
		t.Fatalf("exactly one root edit must have been attempted and failed: %d", rootFails)
	}
	rp.mu.Lock()
	prios := append([]Priority(nil), rp.prios...)
	rp.mu.Unlock()
	if len(prios) != 1 || prios[0] != PriorityDecision {
		t.Fatalf("the woken pass must be served at decision priority: %v", prios)
	}
	if _, queued := e.n.reconcileQueued.Load(e.id); !queued {
		t.Fatal("the due gate-close wake must have queued a reconcile")
	}

	e.drain()
	if countCloses(e) <= closes {
		t.Fatalf("the drain must retry the gate close: %d -> %d", closes, countCloses(e))
	}
	if e.row().GateTs.Valid || e.row().GateClosePending {
		t.Fatalf("the gate must be closed after the drain: %+v", e.row())
	}
}

// With the queue full the reconcile cannot be offered; the Decision mark must still be due at once,
// not held back by the queue-full fallback's retry delay.
func TestCardWokenGateCloseOnAFullQueueIsNotHeld(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	w := e.n.cards
	id := uuid.New()
	for len(e.n.ch) < cap(e.n.ch) {
		e.n.ch <- stateEvent{}
	}
	now := e.clk.now()
	w.wakeAt(id, now, gateCloseWakePrefix+"full-queue")
	e.clk.advance(time.Second)
	now = e.clk.now()

	w.promoteWakes(now)

	w.mu.Lock()
	m := w.dirty[id]
	var prio Priority
	var hold time.Time
	if m != nil {
		prio, hold = m.prio, m.holdUntil
	}
	w.mu.Unlock()
	if m == nil || prio != PriorityDecision || !hold.IsZero() {
		t.Fatalf("want a decision entry with no hold, got entry=%v prio=%v hold=%v", m != nil, prio, hold)
	}
	if got, found, _ := w.pick(now); !found || got.run != id {
		t.Fatalf("the run must be due at once: found=%v", found)
	}
	if _, queued := e.n.reconcileQueued.Load(id); queued {
		t.Fatal("a refused offer must leave no queued marker")
	}
}
