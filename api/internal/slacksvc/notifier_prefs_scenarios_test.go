package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Scenarios over the notification preferences (PRD #4849): the PRD's worked examples through the
// card writer as well as the thread, the held-back markers' commit boundaries, the verifier and
// relink seams under suppression, and what a held-back post does when the owner changes the
// preference before it is redelivered.

// --- a run with a live card whose writer the test drives

// cardPrefsRun is a prefsRun with a real run card source and a card writer the test drives one
// pass at a time on a fake clock, the way the card writer tests do. The drain handlers are driven
// directly (fire, handleHealth), so a card render happens exactly when the test runs the writer.
type cardPrefsRun struct {
	*prefsRun
	src *cardSrc
	clk *budgetClock
}

func newCardPrefsRun(t *testing.T, row *store.SlackNotifyPref, spec parityRunSpec) *cardPrefsRun {
	t.Helper()
	r := newPrefsRun(t, parityCard, row, spec)
	clk := &budgetClock{t: cardRead}
	src := &cardSrc{dto: cardDTO(), clk: clk, start: cardRead}
	r.n.cards.now = clk.now
	r.n.SetRunCardSource(src)
	r.fp.dmFor["U2"] = "D2"
	return &cardPrefsRun{prefsRun: r, src: src, clk: clk}
}

// writer runs card writer passes until none has anything due.
func (r *cardPrefsRun) writer() {
	r.t.Helper()
	for i := 0; i < 50; i++ {
		if processed, _ := r.n.cards.pass(context.Background()); !processed {
			return
		}
	}
	r.t.Fatal("the card writer never went quiet")
}

// drainQueue handles the events the writer queued for the drain (a replacement's reconcile).
func (r *cardPrefsRun) drainQueue() {
	r.t.Helper()
	for i := 0; i < 20; i++ {
		select {
		case ev := <-r.n.ch:
			r.n.handle(context.Background(), ev)
		default:
			return
		}
	}
	r.t.Fatal("the drain never went quiet")
}

// settle runs the writer and the drain until neither has work.
func (r *cardPrefsRun) settle() {
	r.t.Helper()
	for i := 0; i < 10; i++ {
		before := len(r.fp.updateBlocks) + len(r.fp.posts)
		r.writer()
		r.drainQueue()
		if len(r.fp.updateBlocks)+len(r.fp.posts) == before {
			return
		}
	}
	r.t.Fatal("writer and drain never settled")
}

// syncDTO makes the card source's run detail carry the run context's milestones, then applies edit.
func (r *cardPrefsRun) syncDTO(edit func(*apitypes.RunDTO)) {
	r.t.Helper()
	var ms []apitypes.Milestone
	var done, active []string
	for _, f := range []struct {
		raw []byte
		to  any
	}{{r.rc.MilestonesFrozen, &ms}, {r.rc.MilestonesCompleted, &done}, {r.rc.MilestonesInProgress, &active}} {
		if len(f.raw) == 0 {
			continue
		}
		if err := json.Unmarshal(f.raw, f.to); err != nil {
			r.t.Fatal(err)
		}
	}
	r.src.mu.Lock()
	defer r.src.mu.Unlock()
	d := r.src.dto
	d.Milestones, d.MilestonesCompleted, d.MilestonesInProgress = ms, done, active
	p := *d.Progress
	p.MilestoneDone, p.MilestoneTotal, p.ActiveMilestoneID = len(done), len(ms), ""
	if len(active) > 0 {
		p.ActiveMilestoneID = active[0]
	}
	d.Progress = &p
	if edit != nil {
		edit(&d)
	}
	r.src.dto = d
}

// milestones stages `done` of three milestones complete and `active` in progress, on the run
// context and on the card's run detail alike.
func (r *cardPrefsRun) milestones(done int, active string) {
	r.t.Helper()
	r.rc.MilestonesFrozen = parityMilestones(3)
	r.rc.MilestonesCompleted = parityIDs([]string{"M1", "M2", "M3"}[:done]...)
	r.rc.MilestonesInProgress = nil
	if active != "" {
		r.rc.MilestonesInProgress = parityIDs(active)
	}
	r.syncDTO(nil)
}

// rendersAt is every edit made to the root at ts, in order: the fallback and the marshalled blocks.
func (r *cardPrefsRun) rendersAt(ts string) []string {
	r.t.Helper()
	fp := r.fp.fakePoster
	if len(fp.updateRaw) != len(fp.updateBlocks) {
		r.t.Fatalf("poster bookkeeping out of step: %d raw, %d calls", len(fp.updateRaw), len(fp.updateBlocks))
	}
	var out []string
	for i, c := range fp.updateBlocks {
		if c.ts != ts {
			continue
		}
		raw, err := parityJSON(fp.updateRaw[i], false)
		if err != nil {
			r.t.Fatal(err)
		}
		out = append(out, c.fallback+"\n"+htmlUnescaped.Replace(string(raw)))
	}
	return out
}

// htmlUnescaped undoes the HTML escaping some Block Kit types apply to their own JSON, so a date
// token reads as the card renders it.
var htmlUnescaped = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&")

func (r *cardPrefsRun) renders() []string { return r.rendersAt(r.row().RootTs) }

// lastRender is the root as it reads after the newest edit.
func (r *cardPrefsRun) lastRender() string {
	r.t.Helper()
	rs := r.renders()
	if len(rs) == 0 {
		r.t.Fatal("the card writer never edited the root")
	}
	return rs[len(rs)-1]
}

func (r *cardPrefsRun) wantCard(what string, contains ...string) {
	r.t.Helper()
	got := r.lastRender()
	for _, want := range contains {
		if !strings.Contains(got, want) {
			r.t.Errorf("%s: the card does not show %q:\n%s", what, want, clipText(got, 2500))
		}
	}
}

func (r *cardPrefsRun) wantNotCard(what string, omits ...string) {
	r.t.Helper()
	got := r.lastRender()
	for _, no := range omits {
		if strings.Contains(got, no) {
			r.t.Errorf("%s: the card still shows %q:\n%s", what, no, clipText(got, 2500))
		}
	}
}

func clipText(s string, limit int) string {
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}

// threadPosts is the number of replies posted under a root; roots are not counted.
func (r *prefsRun) threadPosts() int {
	n := 0
	for _, p := range r.fp.posts {
		if p.ThreadTS != "" {
			n++
		}
	}
	return n
}

func (r *prefsRun) wantThreadPosts(want int, what string) {
	r.t.Helper()
	if got := r.threadPosts(); got != want {
		r.t.Fatalf("%s: %d thread posts, want %d: %v", what, got, want, postSteps(r.fp.posts))
	}
}

func progressCardOnlyRow() *store.SlackNotifyPref {
	return prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing)
}

func outcomeCardOnlyRow() *store.SlackNotifyPref {
	return prefsRow(apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing)
}

func healthCardOnlyRow() *store.SlackNotifyPref {
	return prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyPing)
}

func specByLabel(t *testing.T, label string) (int, parityRunSpec) {
	t.Helper()
	for i, s := range parityRuns() {
		if s.label == label {
			return i, s
		}
	}
	t.Fatalf("no parity run %q", label)
	return 0, parityRunSpec{}
}

// goldenSteps is the golden's posts recorded under steps with the given prefix.
func goldenSteps(g []postRecord, prefix string) []postRecord {
	var out []postRecord
	for _, r := range g {
		if strings.HasPrefix(r.Step, prefix) {
			out = append(out, r)
		}
	}
	return out
}

// --- PRD example 1: nothing saved, live card

// With no preferences saved the owner gets what they got before preferences existed, and the live
// card shows the run's progress as well: the milestone sequence 1/3, 2/3, 3/3 and the completion
// post exactly what the golden records for those steps, while the root edits advance the milestone
// count and end on the final Completed card.
func TestPrefsExampleOneNoSavedPrefsPostsTodaysThreadAndTheCardShowsProgress(t *testing.T) {
	golden := loadParityGolden(t)
	_, spec := specByLabel(t, "milestones")
	steps := spec.steps
	spec.steps = nil
	r := newCardPrefsRun(t, nil, spec) // no saved row
	r.row().RootTs = "root-milestones"
	root := r.row().RootTs

	// What the card shows after each step that advances the count; the redelivered report edits nothing.
	want := map[string][]string{
		"1-of-3": {"Milestones 1/3", "Milestone 2 of 3"},
		"2-of-3": {"Milestones 2/3", "Milestone 3 of 3"},
		"3-of-3": {"Milestones 3/3"},
	}
	prev := ""
	for _, s := range steps {
		r.fp.step = r.label(s.item)
		if s.edit != nil {
			s.edit(r.parityRun)
		}
		r.syncDTO(nil)
		r.rc.Status = s.state
		r.n.handle(context.Background(), stateEvent{runID: r.id, status: s.state})
		r.writer()
		got := r.lastRender()
		if shows, ok := want[s.item]; ok {
			r.wantCard(s.item, shows...)
			if got == prev {
				t.Errorf("%s: the card was not edited", s.item)
			}
		} else if got != prev {
			t.Errorf("%s: a redelivered report edited the card", s.item)
		}
		prev = got
	}

	// The run completes: the same closing post, and the final card.
	r.fp.step = "completed/done"
	parityMR(r.parityRun)
	finished := parityT0.Add(3 * time.Hour)
	r.syncDTO(func(d *apitypes.RunDTO) {
		d.Progress = &apitypes.RunProgress{State: "done", MilestoneDone: 3, MilestoneTotal: 3}
		d.FinishedAt = &finished
		d.BudgetUsedSeconds = ip(41 * 60)
	})
	r.rc.StatusSince = ts(finished)
	r.rc.Status = "completed"
	r.n.handle(context.Background(), stateEvent{runID: r.id, status: "completed"})
	r.writer()
	r.wantCard("completed", "Completed", "🧩 3/3 milestones")
	r.wantNotCard("completed", "Milestone 3 of 3")
	if !r.row().CardFinalAt.Valid {
		t.Fatalf("the completed card must be recorded as final: %+v", r.row())
	}

	// The thread: the golden's three milestone lines, then its completion post for this run.
	wantPosts := goldenSteps(golden.Card, "milestones/")
	done := goldenSteps(golden.Card, "completed/done")
	if len(wantPosts) != 3 || len(done) != 1 {
		t.Fatalf("the golden has %d milestone lines and %d completion posts, want 3 and 1", len(wantPosts), len(done))
	}
	idx, _ := specByLabel(t, "completed")
	raw, err := parityJSON(done[0], false)
	if err != nil {
		t.Fatal(err)
	}
	swapped := strings.NewReplacer(
		"root-completed", root,
		parityRunID(idx).String(), parityRunID(0).String(),
		fmt.Sprintf("acme/api#%d", 4900+idx), "acme/api#4900",
	).Replace(string(raw))
	var closing postRecord
	if err := json.Unmarshal([]byte(swapped), &closing); err != nil {
		t.Fatal(err)
	}
	if msg := firstParityMismatch(r.fp.posts, append(wantPosts, closing)); msg != "" {
		t.Fatalf("the thread differs from what the golden records: %s", msg)
	}
	if r.n.holdsNudge(r.id) || len(r.pf.suppressed) != 0 || len(r.pf.parkSet) != 0 {
		t.Fatalf("with nothing saved no held-back marker is written: %+v %+v", r.pf.suppressed, r.pf.parkSet)
	}
}

// --- PRD example 2: Progress is Card only, Outcome is Ping me, live card

// The card carries what the held-back thread lines would have said: the milestone count after the
// milestone event and the usage-limit park line (with the retry time of a timed park) after the
// park, while no line was posted for either.
func TestPrefsExampleTwoTheCardCarriesTheHeldBackProgress(t *testing.T) {
	r := newCardPrefsRun(t, progressCardOnlyRow(), parityRunSpec{})

	r.milestones(1, "M2")
	r.fire("running")
	r.writer()
	r.wantThreadPosts(0, "milestone line")
	r.wantCard("after the milestone", "Milestones 1/3", "Milestone 2 of 3")
	if got := r.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
		t.Fatalf("the milestone count must still advance: %+v", got)
	}

	parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
	r.fire("limit_wait")
	r.writer()
	r.wantThreadPosts(0, "timed park")
	retry := parityT0.Add(3 * time.Hour)
	r.wantCard("after the park", "Paused · usage limit", "Claude limit reached. Retry eligible at "+dateToken(retry), "Milestones 1/3")

	resumeEdit(r.parityRun)
	r.fire("running")
	r.writer()
	r.wantThreadPosts(0, "plain resume")
	r.wantCard("after the resume", "Running")
	r.wantNotCard("after the resume", "limit reached", "Retry eligible")
	// The pause is consumed, so switching to Ping me later replays no resume line.
	if r.row().LimitPausedAt.Valid || len(r.ls.limitPauseClr) != 1 {
		t.Fatalf("the park marker must be consumed: %+v clears=%d", r.row().LimitPausedAt, len(r.ls.limitPauseClr))
	}
	r.pf.row = pingPrefsRow()
	r.fire("running")
	r.wantThreadPosts(0, "Ping me after the held-back park and resume")
}

// --- D-m: the card writer may run after the state has moved on

// Card only holds a line back only because the card carries the state, and the card is written
// from the run as it is when the writer runs: a short park and its resume both held back before the
// writer runs leave a card that shows the run running and no park line at all. Nothing was posted.
// This is the documented best-effort boundary of Card only, not a defect.
func TestPrefsDelayedCardWriterShowsTheCurrentStateNotTheHeldBackPark(t *testing.T) {
	r := newCardPrefsRun(t, progressCardOnlyRow(), parityRunSpec{})

	parkEdit("five_hour", 20*time.Minute, 1)(r.parityRun)
	r.fire("limit_wait")
	if !r.row().ParkSuppressedAt.Valid || !r.row().LimitPausedAt.Valid {
		t.Fatalf("the held-back park's markers must be committed: %+v", r.row())
	}
	resumeEdit(r.parityRun)
	r.fire("running")
	if r.row().LimitPausedAt.Valid {
		t.Fatalf("the resume must consume the pause: %+v", r.row().LimitPausedAt)
	}
	if got := len(r.renders()); got != 0 {
		t.Fatalf("the writer has not run yet, but the root was edited %d times", got)
	}

	r.writer() // now the writer runs, after both events
	if got := len(r.renders()); got != 1 {
		t.Fatalf("one pass serves both marks: %d edits", got)
	}
	r.wantCard("the late render", "Running")
	r.wantNotCard("the late render", "limit reached", "Retry eligible", "Paused")
	r.wantThreadPosts(0, "the held-back park and resume")
}

// --- health, live card, Health = Card only

// Both nudges, the near-timeout one that offers the extend command and an ordinary stalled one, are
// held back; the card shows the flag, and for the near-timeout flag the deadline. The held nudge was a
// real one: under Ping me the same event still posts the extend command.
func TestPrefsHealthCardOnlyHoldsBackNudgesAndTheCardShowsTheFlag(t *testing.T) {
	r := newCardPrefsRun(t, healthCardOnlyRow(), parityRunSpec{extCap: 57600})
	r.rc.StartedAt = ts(parityT0)
	r.rc.BudgetWallSeconds = pgtype.Int4{Int32: 7200, Valid: true}
	r.rc.CheckpointTipAt = ts(parityT0.Add(55 * time.Minute))
	ctx := context.Background()

	r.rc.Health = healthStalled
	r.n.handleHealth(ctx, healthEvent{runID: r.id, health: healthStalled, reason: "no tool output for 14 minutes", nudge: true})
	r.writer()
	r.wantThreadPosts(0, "stalled nudge")
	r.wantCard("stalled", "⚠️ stalled")

	slow := healthEvent{runID: r.id, health: healthSlow, reason: "it has used most of its time", nudge: true}
	r.rc.Health = healthSlow
	r.n.handleHealth(ctx, slow)
	r.writer()
	r.wantThreadPosts(0, "near-timeout nudge")
	deadline := *cardDTO().DeadlineAt
	r.wantCard("near timeout", "⚠️ near timeout", "deadline "+dateToken(deadline))
	if r.n.holdsNudge(r.id) {
		t.Fatal("a held-back nudge must not be kept for a relink")
	}

	// The same event under Ping me is the nudge that offers the extend command.
	r.pf.row = pingPrefsRow()
	r.n.handleHealth(ctx, slow)
	r.wantThreadPosts(1, "near-timeout nudge under Ping me")
	if p := r.fp.posts[0]; !strings.Contains(string(p.Blocks), "uzi run extend "+r.id.String()+" --by 2h") {
		t.Fatalf("the held-back nudge was not the extend-bearing one: %s", p.Blocks)
	}
}

// --- D-p: the commit boundaries of the markers a held-back post leaves

// markerFaults fails a marker write once: before the commit (nothing applied, an error reported) or
// as a lost acknowledgement (applied to the fake anchor, then an error reported). The held-back
// park stamp's own failures are TestPrefsParkStampFailures.
type markerFaults struct {
	*cardLive
	clearF, milestoneF, pauseF *writeFault
}

type writeFault struct {
	applied bool
	err     error
}

var errConnReset = errors.New("connection reset")

func faultBefore() *writeFault { return &writeFault{err: errConnReset} }
func faultLostAck() *writeFault {
	return &writeFault{applied: true, err: errConnReset}
}

func (s *markerFaults) once(f **writeFault, call func() (store.SlackRunMessage, error)) (store.SlackRunMessage, error) {
	ft := *f
	if ft == nil {
		return call()
	}
	*f = nil
	if ft.applied {
		if _, err := call(); err != nil {
			return store.SlackRunMessage{}, err
		}
	}
	return store.SlackRunMessage{}, ft.err
}

func (s *markerFaults) ClearSlackRunLimitPause(ctx context.Context, a store.ClearSlackRunLimitPauseParams) (store.SlackRunMessage, error) {
	return s.once(&s.clearF, func() (store.SlackRunMessage, error) { return s.cardLive.ClearSlackRunLimitPause(ctx, a) })
}

func (s *markerFaults) SetSlackRunMilestoneNotified(ctx context.Context, a store.SetSlackRunMilestoneNotifiedParams) (store.SlackRunMessage, error) {
	return s.once(&s.milestoneF, func() (store.SlackRunMessage, error) { return s.cardLive.SetSlackRunMilestoneNotified(ctx, a) })
}

func (s *markerFaults) SetSlackRunLimitPause(ctx context.Context, a store.SetSlackRunLimitPauseParams) (store.SlackRunMessage, error) {
	return s.once(&s.pauseF, func() (store.SlackRunMessage, error) { return s.cardLive.SetSlackRunLimitPause(ctx, a) })
}

func withMarkerFaults(r *prefsRun) *markerFaults {
	r.t.Helper()
	cl, ok := r.n.store.(*cardLive)
	if !ok {
		r.t.Fatalf("unexpected store %T", r.n.store)
	}
	f := &markerFaults{cardLive: cl}
	r.n.store, r.n.cardStore = f, f
	return f
}

// Each marker write that follows a held-back post can fail before it commits or lose its
// acknowledgement. Before the commit the marker is not there, so the next event under Ping me posts
// the line once; with a lost acknowledgement the marker is there, so it posts nothing. Neither
// posts twice. (The park stamp's own cases are TestPrefsParkStampFailures.)
func TestPrefsMarkerCommitBoundaries(t *testing.T) {
	boundaries := []struct {
		name       string
		fault      func() *writeFault
		postsLater int // lines the next event under Ping me posts
	}{
		{"failure before the commit", faultBefore, 1},
		{"lost acknowledgement", faultLostAck, 0},
	}
	for _, b := range boundaries {
		t.Run("resume clear/"+b.name, func(t *testing.T) {
			r := newPrefsRun(t, parityCard, progressCardOnlyRow(), parityRunSpec{})
			fs := withMarkerFaults(r)
			parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
			r.fire("limit_wait")
			resumeEdit(r.parityRun)
			fs.clearF = b.fault()
			r.fire("running")
			r.wantThreadPosts(0, "the held-back resume")
			if fs.clearF != nil {
				t.Fatal("the clear was never attempted")
			}
			if got := r.row().LimitPausedAt.Valid; got != (b.postsLater == 1) {
				t.Fatalf("pause marker present = %v, want %v", got, b.postsLater == 1)
			}

			r.pf.row = pingPrefsRow()
			r.fire("running")
			r.wantThreadPosts(b.postsLater, "the next event under Ping me")
			if b.postsLater == 1 && !strings.Contains(string(r.fp.posts[0].Blocks), "Resumed") {
				t.Fatalf("the line is not the resume line: %s", r.fp.posts[0].Blocks)
			}
			r.fire("running")
			r.wantThreadPosts(b.postsLater, "a further event")
			if r.row().LimitPausedAt.Valid {
				t.Fatalf("the pause must be consumed by now: %+v", r.row().LimitPausedAt)
			}
		})

		t.Run("milestone advance/"+b.name, func(t *testing.T) {
			r := newPrefsRun(t, parityCard, progressCardOnlyRow(), parityRunSpec{})
			fs := withMarkerFaults(r)
			fs.milestoneF = b.fault()
			milestoneEdit(r)
			r.fire("running")
			r.wantThreadPosts(0, "the held-back milestone")
			if fs.milestoneF != nil {
				t.Fatal("the count was never written")
			}
			if got := r.row().MilestonesNotifiedCompleted.Valid; got != (b.postsLater == 0) {
				t.Fatalf("count advanced = %v, want %v", got, b.postsLater == 0)
			}

			r.pf.row = pingPrefsRow()
			r.fire("running")
			r.wantThreadPosts(b.postsLater, "the next event under Ping me")
			if b.postsLater == 1 && !strings.HasPrefix(r.fp.posts[0].Fallback, "🧩 1/3") {
				t.Fatalf("the line is not the milestone line: %q", r.fp.posts[0].Fallback)
			}
			r.fire("running")
			r.wantThreadPosts(b.postsLater, "a further event")
			if got := r.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
				t.Fatalf("the count must be recorded by now: %+v", got)
			}
		})

		t.Run("timed publication park stamp/"+b.name, func(t *testing.T) {
			r := newPrefsRun(t, parityCard, progressCardOnlyRow(), parityRunSpec{})
			fs := withMarkerFaults(r)
			pubParkEdit(2*time.Hour, "")(r.parityRun)
			fs.pauseF = b.fault()
			r.fire("recovery_wait")
			r.wantThreadPosts(0, "the held-back publication park")
			if fs.pauseF != nil {
				t.Fatal("the stamp was never attempted")
			}
			if got := r.row().LimitPausedAt.Valid; got != (b.postsLater == 0) {
				t.Fatalf("park marker present = %v, want %v", got, b.postsLater == 0)
			}

			r.pf.row = pingPrefsRow()
			r.fire("recovery_wait")
			r.wantThreadPosts(b.postsLater, "the next event under Ping me")
			r.fire("recovery_wait")
			r.wantThreadPosts(b.postsLater, "a further event")
			if r.row().ParkKind.String != parkKindForgePublication || !r.row().LimitPausedAt.Valid {
				t.Fatalf("the publication marker must be stamped by now: %+v", r.row())
			}
		})
	}
}

// --- the verifier and the relink handling under suppression

// A held-back post still goes through the verifier: an owner who is no longer deliverable by the
// time the event reaches its send gets no marker advance either, so the line is not lost to the
// Card-only choice, and the next event under Ping me posts it.
func TestPrefsUndeliverableOwnerAdvancesNoMarker(t *testing.T) {
	undeliverableFromTheSend := func(r *prefsRun) {
		r.ls.deliveryCalls = 0
		r.ls.deliveryFn = func(call int) (pgtype.Text, error) {
			if call == 1 { // the event's own deliverable check
				return txt("U1"), nil
			}
			return pgtype.Text{}, pgx.ErrNoRows
		}
	}
	restore := func(r *prefsRun) { r.ls.deliveryFn = nil }

	t.Run("milestone", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, progressCardOnlyRow(), parityRunSpec{})
		milestoneEdit(r)
		undeliverableFromTheSend(r)
		r.fire("running")
		r.wantThreadPosts(0, "an undeliverable owner")
		if len(r.ls.milestoneSet) != 0 || r.row().MilestonesNotifiedCompleted.Valid {
			t.Fatalf("no marker may advance: writes=%v row=%+v", r.ls.milestoneSet, r.row().MilestonesNotifiedCompleted)
		}
		restore(r)
		r.pf.row = pingPrefsRow()
		r.fire("running")
		r.wantThreadPosts(1, "the next event under Ping me")
	})

	t.Run("resume", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, progressCardOnlyRow(), parityRunSpec{})
		parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
		r.fire("limit_wait")
		resumeEdit(r.parityRun)
		undeliverableFromTheSend(r)
		r.fire("running")
		r.wantThreadPosts(0, "an undeliverable owner")
		if len(r.ls.limitPauseClr) != 0 || !r.row().LimitPausedAt.Valid {
			t.Fatalf("the pause must stay: clears=%v marker=%+v", r.ls.limitPauseClr, r.row().LimitPausedAt)
		}
		restore(r)
		r.pf.row = pingPrefsRow()
		r.fire("running")
		r.wantThreadPosts(1, "the next event under Ping me")
	})
}

// With the live card the drain never replaces a root. An owner who relinked is a Mismatch against the
// old anchor: the event marks the card and stops, writing no marker onto the old anchor. The card
// writer's replacement then moves the anchor, and the next event advances the marker on the new one
// without posting.
func TestPrefsRelinkedOwnerMarksTheNewAnchorNotTheOldOne(t *testing.T) {
	r := newCardPrefsRun(t, progressCardOnlyRow(), parityRunSpec{})
	oldChannel, oldRoot := r.row().ChannelID, r.row().RootTs
	r.milestones(1, "M2")
	r.ls.slackID = "U2" // relinked: the verified DM is now D2

	r.fire("running")
	r.wantThreadPosts(0, "the old anchor")
	if len(r.ls.milestoneSet) != 0 || r.row().MilestonesNotifiedCompleted.Valid {
		t.Fatalf("no marker may advance on the old anchor: writes=%v row=%+v", r.ls.milestoneSet, r.row().MilestonesNotifiedCompleted)
	}
	if len(r.ls.invalidated) != 0 || len(r.ls.swapped) != 0 {
		t.Fatalf("the drain must not replace the anchor: %d invalidations, %d swaps", len(r.ls.invalidated), len(r.ls.swapped))
	}
	r.n.cards.mu.Lock()
	_, marked := r.n.cards.dirty[r.id]
	r.n.cards.mu.Unlock()
	if !marked {
		t.Fatal("the run must be marked for the card writer")
	}

	r.settle() // the writer replaces the root; the drain handles its reconcile
	if got := r.row(); got.ChannelID != "D2" || got.RootTs == oldRoot || len(r.ls.swapped) != 1 {
		t.Fatalf("the writer must have replaced the anchor (was %s/%s): %+v", oldChannel, oldRoot, got)
	}
	r.wantThreadPosts(0, "the replacement")
	if r.row().MilestonesNotifiedCompleted.Valid {
		t.Fatalf("nothing was advanced yet: %+v", r.row().MilestonesNotifiedCompleted)
	}

	r.fire("running")
	r.wantThreadPosts(0, "the first event on the new anchor")
	if got := r.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
		t.Fatalf("the marker must advance on the new anchor: %+v", r.row())
	}
	for _, w := range r.ls.writes {
		if w.name == "SetSlackRunMilestoneNotified" && (w.channel != "D2" || w.root != r.row().RootTs) {
			t.Fatalf("the marker was written to %s/%s, want the new anchor %s/%s", w.channel, w.root, "D2", r.row().RootTs)
		}
	}
	r.pf.row = pingPrefsRow()
	r.fire("running")
	r.wantThreadPosts(0, "Ping me after the advance")
}

// The held-back park episode is bound to the run, not the message: it survives the anchor swap, so
// a switch to Ping me after a relink does not announce the old park late.
func TestPrefsHeldBackParkEpisodeSurvivesAnAnchorSwap(t *testing.T) {
	r := newCardPrefsRun(t, progressCardOnlyRow(), parityRunSpec{})
	parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
	episode := r.rc.StatusSince.Time
	r.fire("limit_wait")
	if !sameInstant(r.row().ParkSuppressedAt, episode) {
		t.Fatalf("the held-back episode must be recorded: %+v", r.row().ParkSuppressedAt)
	}

	r.ls.slackID = "U2"
	r.fire("limit_wait") // a Mismatch against the old anchor: the card writer replaces it
	r.settle()
	if len(r.ls.swapped) != 1 || r.row().ChannelID != "D2" {
		t.Fatalf("the anchor must have been replaced: %+v", r.row())
	}
	if !sameInstant(r.row().ParkSuppressedAt, episode) {
		t.Fatalf("the swap must keep the held-back episode: %+v", r.row().ParkSuppressedAt)
	}

	r.pf.row = pingPrefsRow()
	r.fire("limit_wait")
	r.wantThreadPosts(0, "the same episode under Ping me on the new anchor")
}

// --- D-k: the preference is read when the event is handled

// A terminal post an Outcome = Card only held back is not remembered: the same terminal state event,
// delivered again once the owner is on Ping me, follows the current preference and posts.
func TestPrefsRedeliveredTerminalEventFollowsTheCurrentPreference(t *testing.T) {
	r := newPrefsRun(t, parityCard, outcomeCardOnlyRow(), parityRunSpec{})
	parityMR(r.parityRun)
	r.fire("completed")
	r.wantThreadPosts(0, "the held-back completion")

	r.pf.row = pingPrefsRow()
	r.fire("completed")
	r.wantThreadPosts(1, "the same completion under Ping me")
	if p := r.fp.posts[0]; !strings.HasPrefix(p.Fallback, "Completed") || p.ThreadTS != r.row().RootTs {
		t.Fatalf("not the completion reply under the root: %+v", p)
	}
}

// A nudge Health = Card only held back is not remembered either (it is not kept for a relink; see
// TestPrefsHeldHealthNudgeIsNotKeptForARelink): an independent redelivery of the still-current
// health event, in the same episode, follows the current preference and posts.
func TestPrefsRedeliveredHealthNudgeFollowsTheCurrentPreference(t *testing.T) {
	r := newPrefsRun(t, parityCard, healthCardOnlyRow(), parityRunSpec{})
	ev := healthEvent{runID: r.id, health: healthStalled, reason: "no tool output for 14 minutes", nudge: true}
	r.rc.Health = healthStalled
	r.rc.HealthSince = ts(parityT0.Add(time.Hour))
	ctx := context.Background()

	r.n.handleHealth(ctx, ev)
	r.wantThreadPosts(0, "the held-back nudge")
	if r.n.holdsNudge(r.id) {
		t.Fatal("a held-back nudge is not kept")
	}

	r.pf.row = pingPrefsRow()
	r.n.handleHealth(ctx, ev) // the same episode: the health, and its since, are unchanged
	r.wantThreadPosts(1, "the same nudge under Ping me")
	if p := r.fp.posts[0]; p.ThreadTS != r.row().RootTs || !strings.Contains(p.Fallback, "gone quiet") {
		t.Fatalf("not the stalled nudge under the root: %+v", p)
	}
}

// --- automation, durable redelivery

// Two attempts of one durable notification already queued behind each other (the redeliverer's
// claim and the original publish) each settle it through the suppression stamp; neither posts, and
// the delivered stamp is never written. (Against Postgres the second stamp is a no-op: the row
// keeps its first timestamp and reason.)
func TestPrefsAutomationOffQueuedAttemptsAreBothSettledWithoutAPost(t *testing.T) {
	e := newNotifyEnv(t, offAutomationRow())
	id, user := uuid.New(), uuid.New()
	ev := notifyEvent{userID: user, title: "CI auto-fix stopped", kind: "ci_autofix_halted", deliveryID: id}
	e.n.handleNotify(context.Background(), ev)
	e.n.handleNotify(context.Background(), ev)
	if len(e.fp.blocks) != 0 {
		t.Fatalf("an automation notification the owner turned off must not post: %+v", e.fp.blocks)
	}
	want := store.MarkNotificationSlackSuppressedParams{ID: id, Reason: notifysvc.SlackSuppressedReasonPreference}
	if len(e.pf.suppressed) != 2 || e.pf.suppressed[0] != want || e.pf.suppressed[1] != want {
		t.Fatalf("suppressed = %+v, want the stamp twice", e.pf.suppressed)
	}
	if len(e.fs.marked) != 0 {
		t.Fatalf("a suppressed row is never stamped delivered: %v", e.fs.marked)
	}
}

// An attempt already queued follows the preference at its own drain: a flip to Ping me between the
// two drains lets the second one post and stamp the row delivered.
func TestPrefsAutomationOffAFlipBetweenQueuedAttemptsPostsTheSecond(t *testing.T) {
	e := newNotifyEnv(t, offAutomationRow())
	id := uuid.New()
	ev := notifyEvent{userID: uuid.New(), title: "CI auto-fix stopped", kind: "ci_autofix_halted", deliveryID: id}

	e.n.handleNotify(context.Background(), ev)
	if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 1 {
		t.Fatalf("the first attempt under Off: posts=%d suppressed=%v", len(e.fp.blocks), e.pf.suppressed)
	}
	e.pf.row = pingPrefsRow()
	e.n.handleNotify(context.Background(), ev)
	if len(e.fp.blocks) != 1 {
		t.Fatalf("the second attempt under Ping me must post: %d posts", len(e.fp.blocks))
	}
	if len(e.pf.suppressed) != 1 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
		t.Fatalf("suppressed=%v marked=%v, want one suppression then one delivery stamp", e.pf.suppressed, e.fs.marked)
	}
}
