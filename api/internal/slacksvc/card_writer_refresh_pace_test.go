package slacksvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// W10: repeated requests before they are due are one request and one forced pass (the root has no
// sync record, so the pass is a visible chat.update), and a request whose run is excluded before it
// is promoted is dropped without marking anything or starting the owner's floor.
func TestCardRefreshW10RepeatedRequestsAreOneAndAnExcludedRunIsDropped(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.steady()
	base := r.counts()

	for i := 0; i < 5; i++ {
		r.request()
		r.clk.advance(time.Second)
	}
	w := r.n.cards
	w.mu.Lock()
	pending, at := len(w.refusals), w.refusals[r.id].at
	w.mu.Unlock()
	if pending != 1 {
		t.Fatalf("repeated requests must collapse into one, got %d", pending)
	}
	r.clk.advance(cardTelemetryFloor - 5*time.Second - time.Millisecond) // 1 ms before the request is due
	r.serve(0)
	r.clk.advance(time.Millisecond)
	if !r.clk.now().Equal(at) {
		t.Fatalf("a later request moved the due time: clock %v, due %v", r.clk.now(), at)
	}
	r.serve(1)
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	r.clk.advance(10 * time.Minute)
	r.serve(0)
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})

	// An excluded run: refused at the request, and dropped when excluded in between.
	gone, kept := uuid.New(), uuid.New()
	w.exclude(gone)
	r.n.RequestRefusalRefresh(gone, r.owner())
	if r.refusalPending(gone) {
		t.Fatal("a request for an excluded run must be ignored")
	}
	r.n.RequestRefusalRefresh(kept, r.owner())
	w.exclude(kept)
	base = r.counts()
	r.serve(0)
	if r.refusalPending(kept) {
		t.Fatal("the request of a run excluded since must be deleted")
	}
	if _, ok := r.marks()[kept]; ok {
		t.Fatal("no entry may be marked for an excluded run")
	}
	r.wantSince(base, counts{})
	next := uuid.New()
	r.n.RequestRefusalRefresh(next, r.owner())
	r.serve(1) // the dropped request started no floor: the owner's next request goes at once
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
}

// A request is a no-op while the card is off, like every mark.
func TestCardRefreshRequestIsANoOpWhileTheCardIsOff(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.n.SetRunCardSource(nil)
	w := r.n.cards
	r.request()
	w.mu.Lock()
	pending := len(w.refusals)
	w.mu.Unlock()
	if pending != 0 || len(w.wake) != 0 {
		t.Fatalf("a request with the card off must record and wake nothing: %d pending, %d tokens", pending, len(w.wake))
	}
}

// W11: a request made while a pass is writing is not covered by that pass: it read the run before the
// request. The request survives it and costs exactly one forced pass at its time.
func TestCardRefreshW11ARequestMadeDuringAPassSurvivesIt(t *testing.T) {
	r := newRefreshEnv(t, "O")
	r.steady()
	r.taint("N")
	r.setRender("M") // the pass in flight edits M
	r.onEdit = func() { r.request() }
	r.n.markCard(r.id, PriorityStatus)
	base := r.counts()
	r.serve(1)
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	if !r.refusalPending(r.id) {
		t.Fatal("a pass picked before the request must not satisfy it")
	}

	r.onEdit = nil
	r.clk.advance(cardTelemetryFloor - time.Second)
	r.serve(0)
	r.clk.advance(time.Second)
	r.serve(1)
	r.wantSince(base, counts{edits: 2, renders: 2, reads: 2})
	if r.refusalPending(r.id) {
		t.Fatal("the forced pass must consume the request")
	}
}

// W12: a pass that only checks an unchanged fingerprint records nothing, so it does not satisfy a
// request: the root may differ from what the store holds.
func TestCardRefreshW12ACheckOnlyPassDoesNotSatisfyARequest(t *testing.T) {
	r := newRefreshEnv(t, "O")
	r.steady()
	r.setRender("B")
	r.queue(stepLost(timeoutErr())) // taints the root, with no later edit to sync it
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	r.setRender("O") // the render is the stored one again
	r.clk.advance(cardBackoffMin + time.Second)
	setup := r.counts()
	r.serve(1) // only checks
	r.wantSince(setup, counts{checks: 1, reads: 1})

	r.request()
	base := r.counts()
	r.clk.advance(2 * time.Second)
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	r.wantSince(base, counts{checks: 1, reads: 1})
	if !r.refusalPending(r.id) {
		t.Fatal("a check-only pass must leave the request pending")
	}

	r.clk.advance(cardTelemetryFloor)
	r.serve(1)
	r.wantSince(base, counts{edits: 1, renders: 1, checks: 1, reads: 2})
}

// W13: once a recorded forced pass has cleared the force, a telemetry mark that landed during it is
// an ordinary telemetry mark: it waits for the 20 s floor and then only checks.
func TestCardRefreshW13TelemetryMarkDuringAForcedPassKeepsTheFloor(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.steady()
	landed := false
	r.onEdit = func() {
		if !landed {
			landed = true
			r.telemetry()
		}
	}
	r.n.cards.markForced(r.id, PriorityDecision)
	base := r.counts()
	r.serve(1) // the forced pass edits (no sync record), a telemetry mark lands during it
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	written := r.clk.now()
	if entry, force := r.forced(r.id); !entry || force {
		t.Fatalf("the telemetry mark must remain, unforced: entry=%v force=%v", entry, force)
	}
	for i := 1; i < int(cardTelemetryFloor/time.Second); i++ {
		r.clk.advance(time.Second)
		r.serve(0)
	}
	r.clk.advance(time.Second)
	if got := r.clk.now().Sub(written); got != cardTelemetryFloor {
		t.Fatalf("setup: %v after the write", got)
	}
	r.serve(1)
	r.wantSince(base, counts{edits: 1, renders: 1, checks: 1, reads: 2}) // an ordinary telemetry pass: a check
}

// countingContextStore counts the run context reads the writer makes. onRead, when set, runs inside
// each read before it returns (a mark arriving while a pass is reading the run).
type countingContextStore struct {
	*cardLive
	reads  int
	onRead func()
}

func (s *countingContextStore) GetSlackRunContext(ctx context.Context, id uuid.UUID) (store.GetSlackRunContextRow, error) {
	s.reads++
	if s.onRead != nil {
		s.onRead()
	}
	return s.cardLive.GetSlackRunContext(ctx, id)
}

// W14 (mid-pass mark): the forced pass of a terminal run whose owner cannot be delivered to records
// nothing and does not retry. It still ends the force it served: a plain telemetry mark that landed
// while it read the run keeps the entry, but at the telemetry mark's own strength and unforced, so
// it waits out the telemetry floor like any telemetry mark instead of inheriting the force.
func TestCardRefreshW14AServedForceEndsOnANonRetryExitThatRecordedNothing(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.steady()
	st := &countingContextStore{cardLive: r.cl}
	landed := false
	st.onRead = func() {
		if !landed {
			landed = true
			r.n.markCard(r.id, PriorityTelemetry)
		}
	}
	r.n.store, r.n.cardStore = st, st
	r.rc().Status = "completed"
	r.cl.slackID = "" // unlinked
	base := r.counts()

	if !r.n.cards.markForced(r.id, PriorityDecision) {
		t.Fatal("the forced mark must be accepted")
	}
	r.serve(1)
	if !landed || st.reads != 1 {
		t.Fatalf("the telemetry mark must land inside the one pass: landed=%v, %d context reads", landed, st.reads)
	}
	r.wantSince(base, counts{})
	entry, force := r.forced(r.id)
	if !entry || force {
		t.Fatalf("the telemetry mark must remain, with the served force ended: entry=%v force=%v", entry, force)
	}
	if got := r.marks()[r.id]; got != PriorityTelemetry {
		t.Fatalf("the remaining entry must carry the telemetry mark's priority, got %v", got)
	}

	r.clk.advance(cardTelemetryFloor)
	r.serve(1)
	if entry, _ := r.forced(r.id); entry || len(r.marks()) != 0 {
		t.Fatalf("the telemetry pass records nothing and does not retry: the entry must be dropped, marks %v", r.marks())
	}
	r.wantSince(base, counts{})
}

// W14: a forced mark on a terminal run whose owner can no longer be delivered to is dropped like
// any other mark: one pass, no entry left, no second look at the run.
func TestCardRefreshW14ForcedMarkOnAnUndeliverableTerminalRunIsDropped(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.steady()
	st := &countingContextStore{cardLive: r.cl}
	r.n.store, r.n.cardStore = st, st
	r.rc().Status = "completed"
	r.cl.slackID = "" // unlinked
	base := r.counts()

	r.n.cards.markForced(r.id, PriorityDecision)
	r.serve(1)
	if st.reads != 1 {
		t.Fatalf("the pass must read the run context once, got %d", st.reads)
	}
	if entry, _ := r.forced(r.id); entry || len(r.marks()) != 0 {
		t.Fatalf("a pass that records nothing and does not retry must drop the entry: %v", r.marks())
	}
	r.clk.advance(10 * time.Minute)
	r.serve(0)
	if st.reads != 1 {
		t.Fatalf("no second look at the run: %d context reads", st.reads)
	}
	r.wantSince(base, counts{})
}

// W15: a request wakes the writer: the wake channel holds a token, and a writer loop that is
// asleep with nothing pending promotes the request at its time with no other mark.
func TestCardRefreshW15ARequestWakesTheWriter(t *testing.T) {
	t.Run("signals", func(t *testing.T) {
		r := newRefreshEnv(t, "A")
		r.steady()
		w := r.n.cards
		for len(w.wake) > 0 {
			<-w.wake
		}
		r.request()
		if got := len(w.wake); got != 1 {
			t.Fatalf("a request must wake the writer: %d tokens", got)
		}
	})
	t.Run("sleeping loop", func(t *testing.T) {
		r := newRefreshEnv(t, "A")
		r.steady()
		w := r.n.cards
		w.now = time.Now // the loop owns the clock
		seen := make(chan struct{}, 4)
		r.src.mu.Lock()
		r.src.seen = seen
		r.src.mu.Unlock()
		// The request is due 150 ms from now.
		w.setLastWrite(r.id, time.Now().Add(-cardTelemetryFloor+150*time.Millisecond))
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { w.run(ctx); close(stopped) }()
		time.Sleep(100 * time.Millisecond) // the loop has nothing due and sleeps
		r.request()
		select {
		case <-seen:
		case <-time.After(5 * time.Second):
			cancel()
			<-stopped
			t.Fatal("the sleeping writer never promoted the request")
		}
		cancel()
		<-stopped
		if got := len(r.cl.renders); got != 1 {
			t.Fatalf("exactly one forced pass must have been recorded, got %d renders", got)
		}
	})
}

// sharedAnchorRuns returns eight run ids that all resolve, through the env's one fake store, to the
// env's run and anchor: they differ only in the writer's per-run state, which is what the pacing of
// requests is about. Reads and renders are told apart by the run id the writer passes along.
func sharedAnchorRuns() []uuid.UUID {
	runs := make([]uuid.UUID, 8)
	for i := range runs {
		runs[i] = uuid.UUID{0x10, byte(i + 1)}
	}
	return runs
}

// W16: one owner flooding refusals for eight runs costs at most three forced passes (reads and
// chat.updates) in any 60 s window, in the order of the requests' due times, and none is dropped.
func TestCardRefreshW16AnOwnersFloodIsPacedAndLosesNothing(t *testing.T) {
	r := newRefreshEnv(t, "F")
	r.steady()
	runs := sharedAnchorRuns()
	w := r.n.cards

	var readAt, editAt, renderAt []time.Time
	r.src.onRead = func() { readAt = append(readAt, r.clk.now()) }
	r.fp.updErr = func(call int, ts string, blks []slack.Block) error {
		editAt = append(editAt, r.clk.now())
		return r.edit(call, ts, blks)
	}
	baseReads := r.src.reads()
	baseRenders := len(r.cl.renders)
	start := r.clk.now()

	accepted := map[uuid.UUID]int{}
	// The phase: twenty requests, one a second, over the eight runs.
	for s := 0; s < 20; s++ {
		run := runs[s%len(runs)]
		before := r.refusalPending(run)
		r.n.RequestRefusalRefresh(run, r.owner())
		if !before {
			accepted[run]++
		}
		renders := len(r.cl.renders)
		r.writer()
		for i := renders; i < len(r.cl.renders); i++ {
			renderAt = append(renderAt, r.clk.now())
		}
		r.clk.advance(time.Second)
	}
	total := 0
	for _, n := range accepted {
		total += n
	}
	if total < len(runs) {
		t.Fatalf("every run's first request is accepted: %d accepted", total)
	}
	for i := 0; i < 20*int(cardTelemetryFloor/time.Second)+120; i++ {
		renders := len(r.cl.renders)
		r.writer()
		for j := renders; j < len(r.cl.renders); j++ {
			renderAt = append(renderAt, r.clk.now())
		}
		r.clk.advance(time.Second)
	}
	end := r.clk.now()

	if len(w.refusals) != 0 || len(r.marks()) != 0 {
		t.Fatalf("every request must be served: %d pending, marks %v", len(w.refusals), r.marks())
	}
	if got := len(r.cl.renders) - baseRenders; got != total || r.src.reads()-baseReads != total {
		t.Fatalf("one forced pass per accepted request (%d): %d renders, %d reads", total, got, r.src.reads()-baseReads)
	}
	served := map[uuid.UUID]int{}
	var order []uuid.UUID
	for _, p := range r.cl.renders[baseRenders:] {
		served[p.RunID]++
		order = append(order, p.RunID)
	}
	for _, run := range runs {
		if served[run] != accepted[run] {
			t.Fatalf("run %v: %d requests accepted, %d served", run, accepted[run], served[run])
		}
	}
	// The first eight requests were made one second apart, in run order, so they are due in that order.
	for i, run := range runs {
		if order[i] != run {
			t.Fatalf("promotion %d went to %v, want %v (order %v)", i, order[i], run, order)
		}
	}
	for _, series := range []struct {
		name string
		at   []time.Time
	}{{"reads", readAt}, {"chat.updates", editAt}, {"renders", renderAt}} {
		for from := start; from.Before(end); from = from.Add(time.Second) {
			n := 0
			for _, at := range series.at {
				if !at.Before(from) && at.Before(from.Add(time.Minute)) {
					n++
				}
			}
			if n > 3 {
				t.Fatalf("%d %s in the window [%v, +60s): the owner's floor allows three", n, series.name, from.Sub(start))
			}
		}
	}
}

// W16 (order): two requests due at the same time are promoted in the order of the passes picked
// since they were made (seq), not by run id.
func TestCardRefreshW16RequestsDueTogetherGoInSeqOrder(t *testing.T) {
	r := newRefreshEnv(t, "F")
	r.steady()
	high, low := uuid.UUID{0x20, 0xff}, uuid.UUID{0x20, 0x01}
	first := uuid.UUID{0x20, 0x80}
	other := uuid.UUID{0x30}
	r.n.RequestRefusalRefresh(first, r.owner()) // due at once: starts the owner's floor
	r.serve(1)
	r.n.RequestRefusalRefresh(high, r.owner()) // seq 1
	r.n.markCard(other, PriorityStatus)        // a pass is picked in between
	r.serve(1)
	r.n.RequestRefusalRefresh(low, r.owner()) // seq 2, due at the same instant, the lower id
	w := r.n.cards
	w.mu.Lock()
	hi, lo := w.refusals[high], w.refusals[low]
	w.mu.Unlock()
	if !hi.at.Equal(lo.at) || hi.seq >= lo.seq {
		t.Fatalf("setup: want the same due time and an older seq for the higher id: %+v %+v", hi, lo)
	}
	base := len(r.cl.renders)
	r.clk.advance(cardTelemetryFloor)
	r.serve(1)
	r.clk.advance(cardTelemetryFloor)
	r.serve(1)
	got := r.cl.renders[base:]
	if len(got) != 2 || got[0].RunID != high || got[1].RunID != low {
		t.Fatalf("the older request must go first: %+v", got)
	}
}
