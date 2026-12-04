package slacksvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #4846 m3 (unit 3b): the card writer's controls. The writer draws the action row from the run
// row the card's own read came from, only while that row agrees with the run context row, and arms
// a wake for a quiet running card whose Extend window has not opened. The tests drive the writer one
// pass at a time on a fake clock.

// enableExtend wires the extension cap and the instance timeouts the notifier draws Extend from.
func (e *writerCardEnv) enableExtend(capSecs int) {
	e.n.runTimeout = cardTestRunTimeout
	e.n.runWallCeiling = cardTestCeiling
	e.n.extensionCap = func(context.Context) (int, error) { return capSecs, nil }
}

// startRun makes the run context row a running run (2 h wall plus ext seconds of extension) whose
// deadline is in after the fake clock's now.
func (e *writerCardEnv) startRun(in time.Duration, ext int32) {
	rc := e.rc()
	rc.Status = "running"
	rc.HoldReason = pgtype.Text{}
	rc.BudgetWallSeconds = pgtype.Int4{Int32: cardTestWall, Valid: true}
	rc.BudgetExtensionSeconds = ext
	rc.StartedAt = ts(e.clk.now().Add(in - time.Duration(cardTestWall+int64(ext))*time.Second))
}

// parkAtWall makes the run context row a run parked at its time budget.
func (e *writerCardEnv) parkAtWall(ext int32, since time.Time) {
	e.startRun(-time.Minute, ext)
	rc := e.rc()
	rc.Status = "paused"
	rc.HoldReason = pgtype.Text{String: "budget_exhausted", Valid: true}
	rc.StatusSince = ts(since)
}

// rootBlocks is the root's latest render.
func (e *writerCardEnv) rootBlocks() []slack.Block {
	if n := len(e.fp.edited); n > 0 {
		return e.fp.edited[n-1]
	}
	return e.fp.posted[0]
}

// buttons are the root's latest action row, by action id.
func (e *writerCardEnv) buttons() map[string]*slack.ButtonBlockElement {
	out := map[string]*slack.ButtonBlockElement{}
	for _, b := range actionButtons(e.rootBlocks()) {
		out[b.ActionID] = b
	}
	return out
}

func (e *writerCardEnv) wakeKeys() []string {
	w := e.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	var keys []string
	for k := range w.wakeKeys {
		if k.run == e.id {
			keys = append(keys, k.key)
		}
	}
	return keys
}

func (e *writerCardEnv) pendingWakes() []wakeEntry {
	w := e.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]wakeEntry(nil), w.wakes...)
}

func (e *writerCardEnv) wantNoActionRow(t *testing.T) {
	t.Helper()
	for _, b := range e.rootBlocks() {
		if ab, ok := b.(*slack.ActionBlock); ok {
			t.Fatalf("the card carries an action row: %+v", ab)
		}
	}
}

// Example 1 of the PRD: a run near its deadline shows Extend and Cancel run. After the extension
// commits and the decision mark lands, the card shows the new budget and no Extend.
func TestCardExtendExampleOne(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.showDetails() // asserts the budget text, which only the details-on card carries (issue #4952)
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 0)
	e.steady("running")

	btns := e.buttons()
	if btns[ActionCardExtend] == nil || btns[ActionCardExtend].Text.Text != "Extend 1 h" || btns[ActionCardCancel] == nil || len(btns) != 2 {
		t.Fatalf("a run 10 minutes from its deadline must offer Extend 1 h and Cancel run, got %+v", btns)
	}
	if all := emittedText(t, e.rootBlocks()).all(); !strings.Contains(all, "of 120 min budget used") {
		t.Fatalf("the first card must show the 120 min budget: %q", all)
	}
	snap := decodeExtend(t, e.id, btns[ActionCardExtend].Value)
	if snap.Mode != workersvc.CardExtendModeActive || snap.Secs != 3600 || snap.Ext != 0 || !snap.StartedAt.Equal(e.rc().StartedAt.Time) {
		t.Fatalf("the button's snapshot = %+v", snap)
	}
	before := len(e.fp.edited)

	// The service's write commits (an hour more on the budget), then it asks for the decision refresh.
	e.rc().BudgetExtensionSeconds = 3600
	e.src.mu.Lock()
	total := 3 * 3600
	e.src.dto.BudgetTotalSeconds = &total
	e.src.mu.Unlock()
	e.n.MarkDecision(e.id)
	e.settle()

	if len(e.fp.edited) != before+1 {
		t.Fatalf("%d root edits after the extension, want exactly 1", len(e.fp.edited)-before)
	}
	if got := e.fp.prios[before]; got != PriorityDecision {
		t.Fatalf("the refreshed card was served at priority %v, want PriorityDecision (%v)", got, PriorityDecision)
	}
	if all := emittedText(t, e.rootBlocks()).all(); !strings.Contains(all, "of 180 min budget used") || strings.Contains(all, "of 120 min budget used") {
		t.Fatalf("the refreshed card must show the new 180 min budget: %q", all)
	}
	btns = e.buttons()
	if btns[ActionCardExtend] != nil || btns[ActionCardCancel] == nil || len(btns) != 1 {
		t.Fatalf("the refreshed card must keep only Cancel run, got %+v", btns)
	}
}

// A wall-parked card offers Extend and resume, drawn from the park's own timestamp.
func TestCardWallParkOffersExtendAndResume(t *testing.T) {
	e := newWriterCardEnv(t, "paused")
	e.enableExtend(cardTestCap)
	since := time.Date(2026, 11, 29, 14, 20, 0, 123456000, time.UTC)
	e.parkAtWall(0, since)
	e.steady("paused")

	btns := e.buttons()
	b := btns[ActionCardExtend]
	if b == nil || b.Text.Text != "Extend 1 h and resume" || b.Style != slack.StylePrimary || btns[ActionCardCancel] == nil {
		t.Fatalf("a wall park must offer Extend 1 h and resume and Cancel run, got %+v", btns)
	}
	if snap := decodeExtend(t, e.id, b.Value); snap.Mode != workersvc.CardExtendModeWallPark || !snap.StatusSince.Equal(since) || snap.Secs != 3600 {
		t.Fatalf("the park's snapshot = %+v, want mode wall_park since %v, 3600 s", snap, since)
	}
}

// With the rc and the row agreeing, the token's started_at and status_since are the run context row's
// and the displayed DTO's.
func TestCardControlsAgreeWithTheDisplayedState(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 600)
	started := e.rc().StartedAt.Time
	e.src.mu.Lock()
	e.src.dto.StartedAt = &started
	e.src.dto.BudgetExtensionSeconds = 600
	e.src.mu.Unlock()
	e.steady("running")

	b := e.buttons()[ActionCardExtend]
	if b == nil {
		t.Fatal("no Extend button")
	}
	snap := decodeExtend(t, e.id, b.Value)
	e.src.mu.Lock()
	dto := e.src.dto
	e.src.mu.Unlock()
	if !snap.StartedAt.Equal(e.rc().StartedAt.Time) || dto.StartedAt == nil || !snap.StartedAt.Equal(*dto.StartedAt) {
		t.Fatalf("token started_at %v, run context %v, DTO %v", snap.StartedAt, e.rc().StartedAt.Time, dto.StartedAt)
	}
	if snap.Ext != e.rc().BudgetExtensionSeconds || int(snap.Ext) != dto.BudgetExtensionSeconds {
		t.Fatalf("token extension %d, run context %d, DTO %d", snap.Ext, e.rc().BudgetExtensionSeconds, dto.BudgetExtensionSeconds)
	}

	// The same for a park's status_since.
	p := newWriterCardEnv(t, "paused")
	p.enableExtend(cardTestCap)
	since := time.Date(2026, 11, 29, 14, 20, 0, 654321000, time.UTC)
	p.parkAtWall(600, since)
	p.src.mu.Lock()
	p.src.dto.StatusSince = &since
	p.src.mu.Unlock()
	p.steady("paused")
	pb := p.buttons()[ActionCardExtend]
	if pb == nil {
		t.Fatal("no Extend and resume button")
	}
	if snap := decodeExtend(t, p.id, pb.Value); !snap.StatusSince.Equal(since) || !snap.StatusSince.Equal(p.rc().StatusSince.Time) || !snap.StatusSince.Equal(*p.src.dto.StatusSince) {
		t.Fatalf("token status_since %v, want %v from the run context and the DTO", snap.StatusSince, since)
	}
}

// The row the card was read from disagrees with the run context row (the rc says the run is parked,
// the row says it is running): the card draws no action row at all, and one wake re-reads the run
// once after the telemetry floor, which then draws the controls when the two agree. The retry is a
// wake, not a mark: the run has no dirty entry meanwhile, so nothing else of the run waits on it.
func TestCardDisagreeingRowDrawsNoControlsAndRetriesOnce(t *testing.T) {
	e := newWriterCardEnv(t, "paused")
	e.enableExtend(cardTestCap)
	e.parkAtWall(0, time.Date(2026, 11, 29, 14, 20, 0, 0, time.UTC))
	e.src.rowEdit = func(r *store.Run) { r.Status = "running" }

	e.publish("paused")
	w := e.n.cards
	if processed, _ := w.pass(context.Background()); !processed {
		t.Fatal("the pass served nothing")
	}
	e.wantNoActionRow(t)

	if got := e.marks(); len(got) != 0 {
		t.Fatalf("the disagreement left marks %v, want none: the retry is a wake, not a mark", got)
	}
	wakes := e.pendingWakes()
	if want := e.clk.now().Add(cardTelemetryFloor); len(wakes) != 1 || wakes[0].run != e.id || !wakes[0].at.Equal(want) || !strings.HasPrefix(wakes[0].key, "card-agree@") {
		t.Fatalf("pending wakes = %+v, want exactly one card-agree wake at %v", wakes, want)
	}
	reads := e.src.reads()
	e.clk.advance(cardTelemetryFloor - time.Millisecond)
	if e.writer() != 0 || e.src.reads() != reads {
		t.Fatal("the retry was served before the telemetry floor")
	}

	e.src.rowEdit = nil // the two read the same state again
	e.clk.advance(time.Millisecond)
	if served := e.writer(); served != 1 || e.src.reads() != reads+1 {
		t.Fatalf("the retry at the floor served %d passes and read %d times, want one pass and one read", served, e.src.reads()-reads)
	}
	btns := e.buttons()
	if btns[ActionCardExtend] == nil || btns[ActionCardCancel] == nil {
		t.Fatalf("after the retry the card must carry its controls, got %+v", btns)
	}
	// The retry is a plain status refresh: its edit is admitted at status priority, never decision.
	if len(e.fp.prios) == 0 || e.fp.prios[len(e.fp.prios)-1] != PriorityStatus {
		t.Fatalf("the retry's edit priorities = %v, want the last at status priority", e.fp.prios)
	}
	e.clk.advance(2 * cardTelemetryFloor)
	if e.writer() != 0 || e.src.reads() != reads+1 {
		t.Fatalf("a re-read followed the retry: %d reads in all after the disagreement", e.src.reads()-reads)
	}
}

// A disagreement that lasts across passes keeps one retry chain per run: a pass that disagrees while
// the run already has its re-read pending arms no second one, so other marks landing meanwhile cannot
// multiply the run's reads.
func TestCardPersistentDisagreementKeepsOneRetry(t *testing.T) {
	e := newWriterCardEnv(t, "paused")
	e.enableExtend(cardTestCap)
	e.parkAtWall(0, time.Date(2026, 11, 29, 14, 20, 0, 0, time.UTC))
	e.src.rowEdit = func(r *store.Run) { r.Status = "running" } // never agrees
	w := e.n.cards
	reads := e.src.reads()
	for i := range 3 {
		e.publish("paused") // an independent status mark each time
		if processed, _ := w.pass(context.Background()); !processed {
			t.Fatalf("pass %d served nothing", i)
		}
		e.clk.advance(5 * time.Second)
	}
	if got := e.src.reads() - reads; got != 3 {
		t.Fatalf("the three marks read the run %d times, want 3", got)
	}
	retries := 0
	for _, wk := range e.pendingWakes() {
		if wk.run == e.id && strings.HasPrefix(wk.key, cardAgreeWakePrefix) {
			retries++
		}
	}
	if retries != 1 {
		t.Fatalf("pending card-agree wakes = %d, want exactly one per run while one is pending", retries)
	}

	// The chain goes on while the disagreement lasts: the pending retry fires at its time, reads
	// once and, still disagreeing, arms exactly one new retry a floor later; that one fires in turn.
	pendingRetry := func() (wakeEntry, int) {
		var found wakeEntry
		n := 0
		for _, wk := range e.pendingWakes() {
			if wk.run == e.id && strings.HasPrefix(wk.key, cardAgreeWakePrefix) {
				found, n = wk, n+1
			}
		}
		return found, n
	}
	for cycle := range 2 {
		wk, n := pendingRetry()
		if n != 1 {
			t.Fatalf("cycle %d: pending card-agree wakes = %d, want 1", cycle, n)
		}
		before := e.src.reads()
		e.clk.advance(wk.at.Sub(e.clk.now()))
		if served := e.writer(); served != 1 || e.src.reads() != before+1 {
			t.Fatalf("cycle %d: the retry served %d passes and read %d times, want one pass and one read", cycle, served, e.src.reads()-before)
		}
		next, n := pendingRetry()
		if want := e.clk.now().Add(cardTelemetryFloor); n != 1 || !next.at.Equal(want) {
			t.Fatalf("cycle %d: after the retry pending card-agree wakes = %d at %v, want one at %v", cycle, n, next.at, want)
		}
	}
}

// A disagreement paces only its own retry. A decision mark that lands in the pass that disagreed (an
// extension that committed between the pass's run context read and its row read, and the service's
// post-commit refresh right after) is served by the very next pass, not a telemetry floor later; the
// one retry the disagreement asked for still comes at the floor and edits nothing once the card is
// current.
func TestCardDisagreementPacesOnlyItsOwnRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disagree bool
	}{
		{"the pass read a disagreeing row", true},
		{"control: the same mid-pass decision mark, no disagreement", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.enableExtend(cardTestCap)
			e.startRun(10*time.Minute, 0)
			e.steady("running")
			if e.buttons()[ActionCardExtend] == nil {
				t.Fatal("setup: the card must offer Extend")
			}
			edits, reads := e.edits(), e.src.reads()
			fired := false
			e.src.mu.Lock()
			e.src.onRead = func() {
				if fired {
					return
				}
				fired = true
				if tc.disagree {
					e.rc().BudgetExtensionSeconds = 3600 // lands after the run context read, before the row read
				}
				e.n.MarkDecision(e.id)
			}
			e.src.mu.Unlock()
			e.n.markCard(e.id, PriorityStatus)

			// The clock does not move: the status pass and the decision pass are both served now.
			if got := e.writer(); got != 2 || e.src.reads() != reads+2 {
				t.Fatalf("served %d passes with %d reads, want the status pass and the decision pass (2 and 2)", got, e.src.reads()-reads)
			}
			if tc.disagree {
				prios := e.fp.prios[edits:]
				if len(prios) != 2 || prios[0] != PriorityStatus || prios[1] != PriorityDecision {
					t.Fatalf("edit priorities after the disagreement = %v, want [status decision]", prios)
				}
				if btns := e.buttons(); btns[ActionCardExtend] != nil || btns[ActionCardCancel] == nil || len(btns) != 1 {
					t.Fatalf("the decision pass must draw Cancel run only (the hour is on the budget), got %+v", btns)
				}
			}
			editsNow, readsNow := e.edits(), e.src.reads()

			// The disagreement's own retry: one re-read at the floor, none before it, none after it.
			e.clk.advance(cardTelemetryFloor - time.Millisecond)
			if e.writer() != 0 {
				t.Fatal("a pass was served before the telemetry floor")
			}
			e.clk.advance(time.Millisecond)
			wantRetry := 0
			if tc.disagree {
				wantRetry = 1
			}
			if got := e.writer(); got != wantRetry || e.src.reads() != readsNow+wantRetry {
				t.Fatalf("at the floor %d passes and %d reads, want %d of each", got, e.src.reads()-readsNow, wantRetry)
			}
			if e.edits() != editsNow {
				t.Fatalf("the retry edited the card %d times, want none: it was already current", e.edits()-editsNow)
			}
			e.clk.advance(cardTelemetryFloor)
			if e.writer() != 0 {
				t.Fatal("a second re-read followed the retry")
			}
		})
	}
}

// A park's status_since is part of the agreement: a successive park with the same extension total
// has another status_since, so a row of the earlier park draws nothing.
func TestCardSuccessiveParkDrawsNoControls(t *testing.T) {
	e := newWriterCardEnv(t, "paused")
	e.enableExtend(cardTestCap)
	since := time.Date(2026, 11, 29, 14, 20, 0, 0, time.UTC)
	e.parkAtWall(600, since)
	e.src.rowEdit = func(r *store.Run) { r.StatusSince = ts(since.Add(-time.Hour)) }
	e.publish("paused")
	e.writer()

	if len(e.fp.posted) != 1 {
		t.Fatalf("want the card posted, got %d posts", len(e.fp.posted))
	}
	e.wantNoActionRow(t)
}

// Every field of the agreement is checked by the writer: a row that differs in any one draws no
// controls (the unit test pins the fields; this pins that the writer uses the gate).
func TestCardWriterGateCoversEachAgreementField(t *testing.T) {
	for name, edit := range map[string]func(*store.Run){
		"extension":  func(r *store.Run) { r.BudgetExtensionSeconds++ },
		"started at": func(r *store.Run) { r.StartedAt = ts(r.StartedAt.Time.Add(time.Second)) },
		"wall":       func(r *store.Run) { r.BudgetWallSeconds = pgtype.Int4{Int32: cardTestWall + 60, Valid: true} },
		"paused":     func(r *store.Run) { r.BudgetPausedSeconds = 60 },
		"finalize":   func(r *store.Run) { r.BudgetFinalizeSeconds = 60 },
		"kind":       func(r *store.Run) { r.Kind = "task" },
		"interactive": func(r *store.Run) {
			r.Interactive = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.enableExtend(cardTestCap)
			e.startRun(10*time.Minute, 0)
			e.src.rowEdit = edit
			e.publish("running")
			e.writer()
			e.wantNoActionRow(t)
		})
	}
}

// A source that cannot give the row draws no controls at all, Cancel included, and asks for no retry.
func TestCardSourceWithoutRowDrawsNoControls(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 0)
	e.n.SetRunCardSource(rowlessCardSource{e.src})
	e.publish("running")
	e.writer()

	if len(e.fp.posted) != 1 {
		t.Fatalf("want the card posted, got %d posts", len(e.fp.posted))
	}
	e.wantNoActionRow(t)
	if got := len(e.marks()); got != 0 {
		t.Fatalf("a source with no row asked for %d retries, want none", got)
	}
	if len(e.pendingWakes()) != 0 {
		t.Fatal("a source with no row armed a wake")
	}
}

// A running run with no start time has no deadline: Cancel only, no Extend and no wake.
func TestCardRunningWithoutDeadlineHasNoExtendAndNoWake(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 0)
	e.rc().StartedAt = pgtype.Timestamptz{}
	e.steady("running")

	btns := e.buttons()
	if btns[ActionCardExtend] != nil || btns[ActionCardCancel] == nil || len(btns) != 1 {
		t.Fatalf("a run with no deadline must offer Cancel run only, got %+v", btns)
	}
	if len(e.pendingWakes()) != 0 || len(e.wakeKeys()) != 0 {
		t.Fatalf("a run with no deadline armed a wake: %+v %v", e.pendingWakes(), e.wakeKeys())
	}
}

// With no cap reader, a failing one or a cap of 0 the card offers Cancel only.
func TestCardExtensionCapUnavailableOffersNoExtend(t *testing.T) {
	for name, set := range map[string]func(*writerCardEnv){
		"no reader": func(e *writerCardEnv) { e.n.extensionCap = nil },
		"read error": func(e *writerCardEnv) {
			e.n.extensionCap = func(context.Context) (int, error) { return 3600, errors.New("settings unavailable") }
		},
		"cap 0": func(e *writerCardEnv) { e.n.extensionCap = func(context.Context) (int, error) { return 0, nil } },
	} {
		t.Run(name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.enableExtend(cardTestCap)
			set(e)
			e.startRun(10*time.Minute, 0)
			e.steady("running")
			if btns := e.buttons(); btns[ActionCardExtend] != nil || btns[ActionCardCancel] == nil {
				t.Fatalf("buttons = %+v, want Cancel run only", btns)
			}
		})
	}
}

// ---- the quiet-run wake ----

// A running card 40 minutes from its deadline offers no Extend and arms one wake for the instant the
// window opens. The wake fires at status priority, unforced, and the card then offers Extend.
func TestCardExtendWakeOpensTheWindowOfAQuietRun(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(40*time.Minute, 0)
	e.steady("running")
	opens := e.clk.now().Add(25 * time.Minute)

	if btns := e.buttons(); btns[ActionCardExtend] != nil || len(btns) != 1 {
		t.Fatalf("far from the deadline the card must offer Cancel run only, got %+v", btns)
	}
	wakes := e.pendingWakes()
	if len(wakes) != 1 || wakes[0].run != e.id || !wakes[0].at.Equal(opens) || !strings.HasPrefix(wakes[0].key, "extend@") {
		t.Fatalf("pending wakes = %+v, want one extend wake at %v", wakes, opens)
	}
	reads := e.src.reads()

	e.clk.advance(24 * time.Minute)
	if e.writer() != 0 {
		t.Fatal("the wake fired early")
	}
	e.clk.advance(time.Minute + time.Second)
	e.n.cards.promoteWakes(e.clk.now())
	w := e.n.cards
	w.mu.Lock()
	m := w.dirty[e.id]
	prio, forced := Priority(-1), true
	if m != nil {
		prio, forced = m.prio, m.force
	}
	w.mu.Unlock()
	if m == nil || prio != PriorityStatus || forced {
		t.Fatalf("the fired wake left mark %+v (priority %v, forced %v), want a plain status mark", m, prio, forced)
	}
	edits := e.edits()
	e.settle()
	if e.src.reads() != reads+1 || e.edits() != edits+1 {
		t.Fatalf("the wake must produce one read and one edit: reads %d->%d, edits %d->%d", reads, e.src.reads(), edits, e.edits())
	}
	if btns := e.buttons(); btns[ActionCardExtend] == nil || btns[ActionCardExtend].Text.Text != "Extend 1 h" || btns[ActionCardCancel] == nil {
		t.Fatalf("after the wake the card must offer Extend 1 h and Cancel run, got %+v", btns)
	}
	if len(e.pendingWakes()) != 0 {
		t.Fatalf("a fired wake is still pending: %+v", e.pendingWakes())
	}
}

// Inside the window there is nothing to wait for: no wake.
func TestCardExtendNoWakeInsideTheWindow(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 0)
	e.steady("running")
	if len(e.pendingWakes()) != 0 || len(e.wakeKeys()) != 0 {
		t.Fatalf("a wake was armed inside the window: %+v %v", e.pendingWakes(), e.wakeKeys())
	}
}

// The wake is armed even when the pass makes no edit (the fingerprint is unchanged): a telemetry-only
// mark of a quiet run still keeps its wake.
func TestCardExtendWakeIsArmedOnAFingerprintSkip(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(40*time.Minute, 0)
	e.steady("running")
	// Lose the pending wake and its key, as a restart does, then let an unchanged render skip its edit.
	e.n.cards.clearExtendWake(e.id)
	if len(e.pendingWakes()) != 0 {
		t.Fatal("clearExtendWake left a wake")
	}
	edits := e.edits()
	e.n.markCard(e.id, PriorityStatus)
	e.settle()
	if e.edits() != edits {
		t.Fatalf("the unchanged render edited the card (%d edits)", e.edits()-edits)
	}
	if len(e.pendingWakes()) != 1 {
		t.Fatalf("pending wakes = %+v, want the wake re-armed by the skipped pass", e.pendingWakes())
	}
}

// A new identity replaces the pending one and forgets its key; an identity that comes back arms again.
func TestCardExtendWakeIdentityReplacementAndReturn(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(40*time.Minute, 0)
	e.steady("running")
	first := e.pendingWakes()
	if len(first) != 1 {
		t.Fatalf("pending wakes = %+v, want one", first)
	}
	keyA := first[0].key

	// An extension lands: another identity (a later deadline). The earlier wake is gone with its key.
	e.rc().BudgetExtensionSeconds = 1800
	e.n.MarkDecision(e.id)
	e.settle()
	second := e.pendingWakes()
	if len(second) != 1 || second[0].key == keyA || !second[0].at.Equal(first[0].at.Add(30*time.Minute)) {
		t.Fatalf("pending wakes = %+v, want exactly one for the new identity (30 minutes later)", second)
	}
	keys := e.wakeKeys()
	if len(keys) != 1 || keys[0] != second[0].key {
		t.Fatalf("wake keys = %v, want only the new identity's %q (the replaced one's memo key is forgotten)", keys, second[0].key)
	}

	// The first identity returns (the extension is gone): it arms again, replacing the second.
	e.rc().BudgetExtensionSeconds = 0
	e.n.MarkDecision(e.id)
	e.settle()
	third := e.pendingWakes()
	if len(third) != 1 || third[0].key != keyA || !third[0].at.Equal(first[0].at) {
		t.Fatalf("pending wakes = %+v, want the first identity %q armed again", third, keyA)
	}
	if keys := e.wakeKeys(); len(keys) != 1 || keys[0] != keyA {
		t.Fatalf("wake keys = %v, want only %q", keys, keyA)
	}
}

// A fired key stays consumed: replacing identities never un-consumes it, and it is never armed again.
func TestCardExtendWakeFiredKeyNeverRearms(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	w := e.n.cards
	at := e.clk.now().Add(time.Minute)
	const keyA, keyB = extendWakePrefix + "a", extendWakePrefix + "b"

	w.setExtendWake(e.id, at, keyA)
	e.clk.advance(2 * time.Minute)
	w.promoteWakes(e.clk.now()) // A fires
	if len(e.pendingWakes()) != 0 {
		t.Fatal("A is still pending after it fired")
	}
	w.setExtendWake(e.id, e.clk.now().Add(time.Minute), keyB) // another identity arms: A was not pending, so its key stays
	w.setExtendWake(e.id, e.clk.now().Add(time.Minute), keyA) // A comes back: consumed, so it is not armed
	got := e.pendingWakes()
	if len(got) != 1 || got[0].key != keyB {
		t.Fatalf("pending wakes = %+v, want only B (A already fired)", got)
	}
	if keys := e.wakeKeys(); len(keys) != 2 {
		t.Fatalf("wake keys = %v, want A (consumed) and B (armed)", keys)
	}
}

// Another run's wakes, and a gate-close wake, are never touched by the extend rules.
func TestCardExtendWakeRulesLeaveOtherWakesAlone(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	w := e.n.cards
	other := uuid.New()
	at := e.clk.now().Add(time.Hour)
	w.setExtendWake(other, at, extendWakePrefix+"x")
	w.wakeAt(e.id, at, gateCloseWakePrefix+"1")
	w.wakeAt(e.id, at, "deadline-1")

	w.setExtendWake(e.id, at, extendWakePrefix+"a")
	w.setExtendWake(e.id, at, extendWakePrefix+"b")
	w.clearExtendWake(e.id)

	byKey := map[string]uuid.UUID{}
	for _, p := range e.pendingWakes() {
		byKey[p.key] = p.run
	}
	if len(byKey) != 3 || byKey[extendWakePrefix+"x"] != other || byKey[gateCloseWakePrefix+"1"] != e.id || byKey["deadline-1"] != e.id {
		t.Fatalf("pending wakes = %+v, want the other run's extend wake and this run's two others", byKey)
	}
}

// A terminal or not-running render drops the run's pending extend wake and its key.
func TestCardExtendWakeDroppedWhenTheRunStopsRunning(t *testing.T) {
	for _, status := range []string{"completed", "failed", "cancelled", "paused", "queued", "awaiting_input"} {
		t.Run(status, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.enableExtend(cardTestCap)
			e.startRun(40*time.Minute, 0)
			e.steady("running")
			if len(e.pendingWakes()) != 1 {
				t.Fatalf("pending wakes = %+v, want one before the run stops", e.pendingWakes())
			}
			e.publish(status)
			e.settle()
			if len(e.pendingWakes()) != 0 || len(e.wakeKeys()) != 0 {
				t.Fatalf("a %s render left the wake: %+v %v", status, e.pendingWakes(), e.wakeKeys())
			}
		})
	}
}

// A running run whose agreeing row no longer asks for an extend wake drops the wake it had armed,
// with its memo key: the deadline is already inside the window (the card then offers Extend), the run
// lost its deadline, or the run is no longer Extend-eligible (the cap is now zero).
func TestCardExtendWakeDroppedWhenTheAgreeingRowAsksForNone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(e *writerCardEnv)
		extend bool // the card offers Extend after the change
	}{
		{"the deadline is inside the window", func(e *writerCardEnv) { e.startRun(10*time.Minute, 0) }, true},
		{"the run lost its deadline", func(e *writerCardEnv) { e.rc().StartedAt = pgtype.Timestamptz{} }, false},
		{"the cap is now zero", func(e *writerCardEnv) {
			e.n.extensionCap = func(context.Context) (int, error) { return 0, nil }
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.enableExtend(cardTestCap)
			e.startRun(40*time.Minute, 0)
			e.steady("running")
			if wakes := e.pendingWakes(); len(wakes) != 1 || !strings.HasPrefix(wakes[0].key, extendWakePrefix) || len(e.wakeKeys()) != 1 {
				t.Fatalf("setup: pending wakes %+v and keys %v, want one extend wake and its key", wakes, e.wakeKeys())
			}

			tc.change(e)
			e.n.markCard(e.id, PriorityStatus)
			e.settle()

			if wakes := e.pendingWakes(); len(wakes) != 0 {
				t.Fatalf("an obsolete extend wake survived: %+v", wakes)
			}
			if keys := e.wakeKeys(); len(keys) != 0 {
				t.Fatalf("the obsolete wake's memo key survived: %v", keys)
			}
			btns := e.buttons()
			if (btns[ActionCardExtend] != nil) != tc.extend || btns[ActionCardCancel] == nil {
				t.Fatalf("buttons = %+v, want Cancel run and Extend=%v", btns, tc.extend)
			}
		})
	}
}

// A mismatch between rc and row changes nothing about the extend wake: the retry decides. The
// disagreement adds only its own re-read wake.
func TestCardExtendWakeUntouchedByADisagreement(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(40*time.Minute, 0)
	e.steady("running")
	want := e.pendingWakes()
	if len(want) != 1 || !strings.HasPrefix(want[0].key, extendWakePrefix) {
		t.Fatalf("pending wakes = %+v, want the one extend wake", want)
	}

	e.src.rowEdit = func(r *store.Run) { r.BudgetExtensionSeconds++ }
	e.n.markCard(e.id, PriorityStatus)
	w := e.n.cards
	if processed, _ := w.pass(context.Background()); !processed {
		t.Fatal("the pass served nothing")
	}
	got := e.pendingWakes()
	if len(got) != 2 || got[0] != want[0] {
		t.Fatalf("pending wakes = %+v, want %+v unchanged and one more", got, want[0])
	}
	if !strings.HasPrefix(got[1].key, cardAgreeWakePrefix) || !got[1].at.Equal(e.clk.now().Add(cardTelemetryFloor)) {
		t.Fatalf("the added wake = %+v, want the disagreement's re-read at the telemetry floor", got[1])
	}
}
