package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"
)

// PRD #4846 m3: the card writer's refresh mechanics. A forced redraw ignores the stored fingerprint
// and skips the chat.update only when the in-memory sync record proves Slack shows the render; a
// refusal request is paced per owner and is satisfied by a later recorded pass; every chat.update
// attempt is classified by whether Slack may have applied it. The tests drive the writer one pass at
// a time on a fake clock against a fake Slack that models what the root shows.

// landing is what an edit attempt does to the message the fake Slack holds.
type landing int

const (
	landsNow   landing = iota // applied before the reply (the default, with a nil error)
	landsNever                // refused: the message is unchanged
	landsLate                 // applied after the caller gave up (a lost reply): see landLate
)

// editStep scripts one UpdateBlocks attempt: its error and whether Slack applies the edit.
type editStep struct {
	err   error
	lands landing
}

func stepRefused(err error) editStep { return editStep{err: err, lands: landsNever} }
func stepLost(err error) editStep    { return editStep{err: err, lands: landsLate} }

func timeoutErr() error {
	return &url.Error{Op: "Post", URL: "https://slack.example/api/chat.update", Err: context.DeadlineExceeded}
}

// refreshEnv is the card writer env with a fingerprint the test controls (the render) and a model of
// the fingerprint Slack shows on each root. Every UpdateBlocks attempt runs the next scripted step,
// or succeeds when the script is empty.
type refreshEnv struct {
	*writerCardEnv
	mu     sync.Mutex
	render string
	shows  map[string]string // root ts -> the fingerprint Slack shows there
	late   []lateEdit
	script []editStep
	onEdit func() // runs inside each attempt, before it lands (a mark arriving mid-write)
}

type lateEdit struct{ ts, fp string }

func newRefreshEnv(t *testing.T, render string) *refreshEnv {
	t.Helper()
	r := &refreshEnv{writerCardEnv: newWriterCardEnv(t, "running"), render: render, shows: map[string]string{}}
	// The scripted fingerprint models the details-on card: a compact card marks its own fingerprint.
	r.showDetails()
	r.n.cards.fingerprint = func(string, []slack.Block) string { return r.currentRender() }
	r.fp.updErr = r.edit
	return r
}

func (r *refreshEnv) currentRender() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.render
}

func (r *refreshEnv) setRender(fp string) {
	r.mu.Lock()
	r.render = fp
	r.mu.Unlock()
}

func (r *refreshEnv) queue(steps ...editStep) {
	r.mu.Lock()
	r.script = append(r.script, steps...)
	r.mu.Unlock()
}

func (r *refreshEnv) clearScript() {
	r.mu.Lock()
	r.script = nil
	r.mu.Unlock()
}

func (r *refreshEnv) showing(ts string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.shows[ts]
}

func (r *refreshEnv) setShowing(ts, fp string) {
	r.mu.Lock()
	r.shows[ts] = fp
	r.mu.Unlock()
}

// landLate applies the edits whose replies were lost, in the order they were made.
func (r *refreshEnv) landLate() {
	r.mu.Lock()
	for _, l := range r.late {
		r.shows[l.ts] = l.fp
	}
	r.late = nil
	r.mu.Unlock()
}

// edit is the cardPoster's UpdateBlocks hook.
func (r *refreshEnv) edit(_ int, ts string, _ []slack.Block) error {
	r.mu.Lock()
	fp := r.render
	var st editStep
	if len(r.script) > 0 {
		st, r.script = r.script[0], r.script[1:]
	}
	hook := r.onEdit
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch st.lands {
	case landsNow:
		r.shows[ts] = fp
	case landsLate:
		r.late = append(r.late, lateEdit{ts, fp})
	}
	return st.err
}

// steady creates the card and records what Slack shows on its root.
func (r *refreshEnv) steady() {
	r.t.Helper()
	r.writerCardEnv.steady("running")
	r.setShowing(r.root(), r.currentRender())
}

func (r *refreshEnv) root() string { return r.row().RootTs }

func (r *refreshEnv) owner() uuid.UUID { return r.rc().UserID }

func (r *refreshEnv) request() { r.n.RequestRefusalRefresh(r.id, r.owner()) }

// serve runs writer passes until quiet and requires exactly want runs served.
func (r *refreshEnv) serve(want int) {
	r.t.Helper()
	if got := r.writer(); got != want {
		r.t.Fatalf("the writer served %d runs, want %d", got, want)
	}
}

// taint leaves the root tainted by an edit of unknown outcome, with the store, the render and the
// sync record on final: an edit that timed out (and has not landed), then an edit of final that
// Slack acknowledged. The clock is a backoff later.
func (r *refreshEnv) taint(final string) {
	r.t.Helper()
	r.setRender("T")
	r.queue(stepLost(timeoutErr()))
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	r.setRender(final)
	r.clk.advance(cardBackoffMin + time.Second)
	r.serve(1)
	if got := r.row().CardFingerprint.String; got != final {
		r.t.Fatalf("setup: the store must record %q, got %q", final, got)
	}
}

// refusalPending reports whether the run has a pending refusal request.
func (r *refreshEnv) refusalPending(run uuid.UUID) bool {
	w := r.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.refusals[run]
	return ok
}

// forced reports whether the run's dirty entry exists and is forced.
func (r *refreshEnv) forced(run uuid.UUID) (entry, force bool) {
	w := r.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.dirty[run]
	if e == nil {
		return false, false
	}
	return true, e.force
}

// counts is the writer's observable output so far.
type counts struct{ edits, renders, checks, reads int }

func (r *refreshEnv) counts() counts {
	return counts{edits: r.edits(), renders: len(r.cl.renders), checks: len(r.cl.checks), reads: r.src.reads()}
}

func (c counts) since(o counts) counts {
	return counts{c.edits - o.edits, c.renders - o.renders, c.checks - o.checks, c.reads - o.reads}
}

func (r *refreshEnv) wantSince(base, want counts) {
	r.t.Helper()
	if got := r.counts().since(base); got != want {
		r.t.Fatalf("since the baseline: %+v, want %+v", got, want)
	}
}

// A forced mark is a mark that also asks for the redraw: same entry, same priority rules, an excluded
// run refused, and a later plain mark leaves the force alone.
func TestCardRefreshForcedMarkIsAMarkThatAlsoForces(t *testing.T) {
	r := newRefreshEnv(t, "A")
	w := r.n.cards
	gone := uuid.New()
	w.exclude(gone)
	if w.markForced(gone, PriorityDecision) {
		t.Fatal("an excluded run must refuse the forced mark")
	}
	if _, ok := r.marks()[gone]; ok {
		t.Fatal("an excluded run must get no entry")
	}

	if !w.markForced(r.id, PriorityStatus) {
		t.Fatal("a live run must take the forced mark")
	}
	if got := r.marks()[r.id]; got != PriorityStatus {
		t.Fatalf("the entry must carry the mark's priority, got %v", got)
	}
	w.mark(r.id, PriorityDecision)
	w.mu.Lock()
	e := *w.dirty[r.id]
	w.mu.Unlock()
	if !e.force || e.prio != PriorityDecision || e.forceGen != 1 || e.gen != 2 {
		t.Fatalf("a plain mark must raise the priority and keep the force at its own gen: %+v", e)
	}
}

// W1: the store recorded A, Slack shows B, the render is A, and the writer has no sync record (a
// restart, or an edit made by an earlier process). One refusal request repairs it with exactly one
// chat.update and one recorded render, and nothing follows.
func TestCardRefreshW1StoreAndSlackDisagree(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.steady()
	r.setShowing(r.root(), "B")
	base := r.counts()

	r.request()
	r.serve(0) // paced: the run was written just now
	r.clk.advance(cardTelemetryFloor - time.Second)
	r.serve(0)
	r.wantSince(base, counts{})
	r.clk.advance(time.Second)
	r.serve(1)

	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	if got := r.showing(r.root()); got != "A" {
		t.Fatalf("Slack must show the render again, shows %q", got)
	}
	if r.refusalPending(r.id) {
		t.Fatal("the request must be consumed")
	}
	if entry, _ := r.forced(r.id); entry || len(r.marks()) != 0 {
		t.Fatalf("the forced entry must be done: %v", r.marks())
	}
	for i := 0; i < 20; i++ {
		r.clk.advance(30 * time.Second)
		r.serve(0)
	}
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
}

// W2: an edit whose reply timed out may land after a later one. The root stays tainted after a later
// success, so every refusal request repairs it with a chat.update; once the root is replaced, the new
// root is clean and, after one acknowledged edit, takes the no-edit shortcut.
func TestCardRefreshW2LateEditTaintsTheRootUntilItIsReplaced(t *testing.T) {
	r := newRefreshEnv(t, "O")
	r.steady()
	oldRoot := r.root()

	r.setRender("B")
	r.queue(stepLost(timeoutErr()))
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1) // B times out
	r.setRender("A")
	r.clk.advance(cardBackoffMin + time.Second)
	r.serve(1) // A is acknowledged and recorded
	if got := r.row().CardFingerprint.String; got != "A" {
		t.Fatalf("the store must record A, got %q", got)
	}
	r.landLate() // Slack applies the lost B after A
	if got := r.showing(oldRoot); got != "B" {
		t.Fatalf("setup: Slack must show the late edit, shows %q", got)
	}

	for i := 1; i <= 2; i++ { // the first and a later request on the same root both edit
		base := r.counts()
		r.request()
		r.clk.advance(cardTelemetryFloor)
		r.serve(1)
		r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
		if got := r.showing(oldRoot); got != "A" {
			t.Fatalf("request %d: Slack must show A again, shows %q", i, got)
		}
	}

	// The owner relinks: the root is replaced.
	r.cl.slackID = "U2"
	r.n.markCard(r.id, PriorityStatus)
	r.settle()
	newRoot := r.root()
	if newRoot == oldRoot || r.row().ChannelID != "D2" {
		t.Fatalf("the root must be replaced: %+v", r.row())
	}
	r.setShowing(newRoot, "A")

	// An edit the new root acknowledges makes it synced; the old root's taint does not follow.
	r.setRender("C")
	r.clk.advance(time.Second)
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	if got := r.showing(newRoot); got != "C" {
		t.Fatalf("setup: the new root must show C, shows %q", got)
	}
	base := r.counts()
	r.request()
	r.clk.advance(cardTelemetryFloor)
	r.serve(1)
	r.wantSince(base, counts{renders: 1, reads: 1}) // no chat.update: the shortcut
}

// W3: a request is satisfied by any later pass that records, so a decision or terminal write made
// before the request is due leaves nothing to redraw at its time.
func TestCardRefreshW3ARecordedPassAfterTheRequestSatisfiesIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		render string
		mark   func(r *refreshEnv)
	}{
		{"decision", "D", func(r *refreshEnv) { r.n.MarkDecision(r.id) }},
		{"terminal state", "final", func(r *refreshEnv) { r.publish("completed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRefreshEnv(t, "O")
			r.steady()
			r.taint("N")
			t0 := r.clk.now()
			r.n.cards.setLastWrite(r.id, t0.Add(-5*time.Second))
			r.request()
			w := r.n.cards
			w.mu.Lock()
			at := w.refusals[r.id].at
			w.mu.Unlock()
			if !at.Equal(t0.Add(15 * time.Second)) {
				t.Fatalf("the request must be due 20 s after the last write, at %v (t0 %v)", at, t0)
			}

			r.clk.advance(time.Second)
			r.setRender(tc.render) // the run moved on
			tc.mark(r)
			base := r.counts()
			if processed, _ := w.pass(context.Background()); !processed {
				t.Fatal("the mark must be served at once")
			}
			if r.refusalPending(r.id) {
				t.Fatal("a pass that recorded after the request must satisfy it")
			}
			r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})

			r.drain()
			base = r.counts()
			for i := 0; i < 40; i++ {
				r.clk.advance(5 * time.Second)
				r.writer()
			}
			if got := r.counts().since(base); got.edits != 0 || got.renders != 0 {
				t.Fatalf("nothing may be redrawn at the request's time: %+v", got)
			}
		})
	}
}

// W5: every retry exit keeps the force, and the retry writes although the stored fingerprint equals
// the render. The root has no sync record, so only the force makes the retry edit.
func TestCardRefreshW5EveryRetryExitKeepsTheForce(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(r *refreshEnv)
		// first is what the first pass costs, after is the retry's cost on top of it.
		first, after counts
		disarm       func(r *refreshEnv)
	}{
		{"budget denial", func(r *refreshEnv) { r.queue(stepRefused(fmt.Errorf("edit: %w", ErrSlackBudgetDenied))) },
			counts{edits: 1, reads: 1}, counts{edits: 1, renders: 1, reads: 1}, nil},
		{"429", func(r *refreshEnv) {
			r.queue(stepRefused(&slack.RateLimitedError{RetryAfter: 30 * time.Second}))
		}, counts{edits: 1, reads: 1}, counts{edits: 1, renders: 1, reads: 1}, nil},
		{"edit error", func(r *refreshEnv) { r.queue(stepRefused(errors.New("boom"))) },
			counts{edits: 1, reads: 1}, counts{edits: 1, renders: 1, reads: 1}, nil},
		{"record failure", func(r *refreshEnv) { r.cl.forceMiss = "RecordSlackCardRender" },
			counts{edits: 1, renders: 1, reads: 1}, counts{renders: 1, reads: 1}, // the retry takes the proven shortcut
			func(r *refreshEnv) { r.cl.forceMiss = "" }},
		{"read permit wait", func(r *refreshEnv) {
			w := r.n.cards
			w.mu.Lock()
			for i := 0; i < cardReadsPerWindow; i++ {
				w.reads = append(w.reads, r.clk.now())
			}
			w.mu.Unlock()
		}, counts{}, counts{edits: 1, renders: 1, reads: 1}, nil},
		{"edit not before", func(r *refreshEnv) {
			w := r.n.cards
			w.mu.Lock()
			w.editNotBefore = r.clk.now().Add(30 * time.Second)
			w.mu.Unlock()
		}, counts{}, counts{edits: 1, renders: 1, reads: 1}, nil},
		{"undeliverable memo", func(r *refreshEnv) {
			w := r.n.cards
			w.setUndeliverable(r.owner(), r.clk.now().Add(30*time.Second), w.linkGeneration(r.owner()))
		}, counts{}, counts{edits: 1, renders: 1, reads: 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRefreshEnv(t, "A")
			r.steady()
			base := r.counts()
			tc.arm(r)
			if !r.n.cards.markForced(r.id, PriorityDecision) {
				t.Fatal("the mark must be accepted")
			}
			r.serve(1)
			r.wantSince(base, tc.first)
			if entry, force := r.forced(r.id); !entry || !force {
				t.Fatalf("a retry exit must keep the forced entry: entry=%v force=%v", entry, force)
			}
			r.clearScript()
			if tc.disarm != nil {
				tc.disarm(r)
			}
			r.clk.advance(2 * time.Minute)
			r.serve(1)
			r.wantSince(base, counts{
				edits:   tc.first.edits + tc.after.edits,
				renders: tc.first.renders + tc.after.renders,
				reads:   tc.first.reads + tc.after.reads,
			})
			if entry, _ := r.forced(r.id); entry {
				t.Fatal("the retry recorded: the force must be over")
			}
			if len(r.cl.checks) != base.checks {
				t.Fatal("a forced pass must record a render, never only check")
			}
		})
	}
}

// W6: a forced mark that lands while a forced pass writes survives it: the pass records, but the
// newer request is still owed, so a second forced write follows.
func TestCardRefreshW6ANewerForcedMarkSurvivesARecordedPass(t *testing.T) {
	r := newRefreshEnv(t, "O")
	r.steady()
	r.taint("N") // tainted: every forced pass edits
	base := r.counts()
	landed := false
	r.onEdit = func() {
		if !landed {
			landed = true
			r.n.cards.markForced(r.id, PriorityDecision)
		}
	}
	r.n.cards.markForced(r.id, PriorityDecision)
	if processed, _ := r.n.cards.pass(context.Background()); !processed {
		t.Fatal("the forced mark must be served")
	}
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	if entry, force := r.forced(r.id); !entry || !force {
		t.Fatalf("the newer forced mark must keep the entry forced: entry=%v force=%v", entry, force)
	}
	if processed, _ := r.n.cards.pass(context.Background()); !processed {
		t.Fatal("the newer forced mark must be served")
	}
	r.wantSince(base, counts{edits: 2, renders: 2, reads: 2})
	if entry, _ := r.forced(r.id); entry {
		t.Fatal("the second pass recorded: nothing is owed")
	}
}

// W7: on a root the writer knows Slack shows the render on, a forced pass makes no chat.update; and
// when recording fails after a definite Slack success, the retry records without a second edit.
func TestCardRefreshW7ProvenShortcutAndRecordFailureAfterAnEdit(t *testing.T) {
	t.Run("proven shortcut", func(t *testing.T) {
		r := newRefreshEnv(t, "O")
		r.steady()
		r.setRender("B")
		r.n.markCard(r.id, PriorityStatus)
		r.serve(1) // B acknowledged: the root is synced on B
		base := r.counts()
		r.n.cards.markForced(r.id, PriorityDecision)
		r.serve(1)
		r.wantSince(base, counts{renders: 1, reads: 1})
		if entry, _ := r.forced(r.id); entry {
			t.Fatal("the shortcut recorded the render: the force must be over")
		}
	})
	t.Run("record failure after an edit", func(t *testing.T) {
		r := newRefreshEnv(t, "O")
		r.steady()
		r.setRender("B")
		r.n.markCard(r.id, PriorityStatus)
		r.serve(1)
		r.setRender("C") // the synced fingerprint is B: the forced pass must edit
		base := r.counts()
		r.cl.forceMiss = "RecordSlackCardRender"
		r.n.cards.markForced(r.id, PriorityDecision)
		r.serve(1)
		r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
		if got := r.showing(r.root()); got != "C" {
			t.Fatalf("Slack must show the edit that was acknowledged, shows %q", got)
		}
		r.cl.forceMiss = ""
		r.clk.advance(cardBackoffMin + time.Second)
		r.serve(1)
		r.wantSince(base, counts{edits: 1, renders: 2, reads: 2}) // recorded again, no second edit
		if entry, _ := r.forced(r.id); entry {
			t.Fatal("the retry recorded: the force must be over")
		}
	})
}

// W9: marks that are not forced keep the equal-fingerprint skip, however the run is marked, on a
// root with no sync record and on a tainted one: they never edit and never repair a disagreement.
func TestCardRefreshW9UnforcedMarksKeepTheFingerprintSkip(t *testing.T) {
	for _, tainted := range []bool{false, true} {
		name := "no sync record"
		if tainted {
			name = "tainted root"
		}
		t.Run(name, func(t *testing.T) {
			r := newRefreshEnv(t, "A")
			r.steady()
			if tainted {
				r.taint("A")
			}
			r.setShowing(r.root(), "B") // Slack differs from the store, which no unforced mark may fix
			base := r.counts()

			passes := 0
			serve := func() {
				r.clk.advance(cardTelemetryFloor + time.Second)
				passes += r.writer()
			}
			r.publish("running")
			serve()
			r.n.MarkDecision(r.id)
			serve()
			r.n.WakeAt(r.id, r.clk.now().Add(time.Second), "w9")
			r.clk.advance(2 * time.Second)
			serve()
			r.telemetry()
			serve()
			r.n.markCard(r.id, PriorityStatus) // what a reconcile sweep marks
			serve()
			r.n.markCard(r.id, PriorityTelemetry)
			serve()
			got := r.counts().since(base)
			if got.edits != 0 || got.renders != 0 || got.checks != passes || passes < 6 {
				t.Fatalf("unforced marks must only check: %+v over %d passes", got, passes)
			}
			if r.showing(r.root()) != "B" {
				t.Fatal("an unforced mark must leave Slack alone")
			}
		})
	}
}
