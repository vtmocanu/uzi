package slacksvc

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The notifier's App Home signal (PRD #4848 module 3 trigger (b)): SetHomeMarker is called for every
// markCard above Telemetry (state, health, gate/question, decision), the card sweep's status, terminal
// and invalidated marks and an anchor invalidation, with the card on or off. It is not called for a
// telemetry mark or for a retry, wake or link-confirm mark (markCardAfter, WakeAt, OnLinkConfirmed).
// The tests run on the card writer's fakes (card_writer_test.go).

// homeMarks records the run ids the notifier marked for the Home.
type homeMarks struct {
	mu  sync.Mutex
	ids []uuid.UUID
}

func (m *homeMarks) mark(id uuid.UUID) {
	m.mu.Lock()
	m.ids = append(m.ids, id)
	m.mu.Unlock()
}

// take returns the marks since the last take.
func (m *homeMarks) take() []uuid.UUID {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.ids
	m.ids = nil
	return out
}

func wantMarked(t *testing.T, what string, got []uuid.UUID, want uuid.UUID) {
	t.Helper()
	if len(got) == 0 {
		t.Errorf("%s: the Home was not marked", what)
		return
	}
	for _, id := range got {
		if id != want {
			t.Errorf("%s: the Home was marked for %s, want %s", what, id, want)
		}
	}
}

func TestHomeMarker_StateHealthAndDecisionMarksReachTheMarkerWithTheCardOnAndOff(t *testing.T) {
	for _, cardOn := range []bool{true, false} {
		name := "card off"
		if cardOn {
			name = "card on"
		}
		t.Run(name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			if !cardOn {
				e.n.SetRunCardSource(nil)
			}
			rec := &homeMarks{}
			e.n.SetHomeMarker(rec.mark)
			cases := []struct {
				what string
				do   func()
			}{
				{"a state change", func() { e.n.PublishState(e.id, "paused") }},
				{"a terminal state", func() { e.n.PublishState(e.id, "completed") }},
				{"a health flip", func() { e.n.PublishHealth(e.id, "stalled", "quiet", false) }},
				{"a decision resolved from Slack", func() { e.n.MarkDecision(e.id) }},
			}
			for _, tc := range cases {
				tc.do()
				wantMarked(t, tc.what, rec.take(), e.id)
			}
			if cardOn != (len(e.marks()) > 0) {
				t.Errorf("the card marks were %v with the card %v: the Home mark must not depend on the card", e.marks(), cardOn)
			}
		})
	}
}

func TestHomeMarker_TelemetryMarksNeverReachTheMarker(t *testing.T) {
	for _, cardOn := range []bool{true, false} {
		e := newWriterCardEnv(t, "running")
		if !cardOn {
			e.n.SetRunCardSource(nil)
		}
		rec := &homeMarks{}
		e.n.SetHomeMarker(rec.mark)
		e.n.chatDecided.Store(e.id, false) // already classified non-chat: the chat path skips it
		for i := 0; i < 12; i++ {
			for _, kind := range []string{"tool_use", "progress_note", "result"} {
				e.n.PublishMessage(e.id, 0, kind, "", "", "", nil, time.Time{})
			}
		}
		if got := rec.take(); len(got) != 0 {
			t.Errorf("card on=%v: %d telemetry marks reached the Home", cardOn, len(got))
		}
		if cardOn && e.marks()[e.id] != PriorityTelemetry {
			t.Errorf("setup: the card must have been marked at telemetry priority, got %v", e.marks())
		}
	}
}

func TestHomeMarker_NilTurnsItOff(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	rec := &homeMarks{}
	e.n.SetHomeMarker(rec.mark)
	e.n.SetHomeMarker(nil)
	e.n.PublishState(e.id, "paused")
	if got := rec.take(); len(got) != 0 {
		t.Errorf("a nil marker still called the old one %d times", len(got))
	}
	e.n.SetHomeMarker(rec.mark)
	e.n.PublishState(e.id, "running")
	wantMarked(t, "a marker set again", rec.take(), e.id)
}

// The reconcile sweep's direct mark: a status the Home may have missed marks it; telemetry-only
// drift and thread work alone do not.
func TestHomeMarker_TheSweepMarksTheHomeForStatusAndNotForTelemetryDrift(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	sw := e.withSweep()
	rec := &homeMarks{}
	e.n.SetHomeMarker(rec.mark)
	row := func(status string, card, thread, invalidated, statusChanged bool) store.ClaimSlackCardSweepRow {
		r := e.claimRow(status, card, thread, invalidated)
		r.StatusChanged = statusChanged
		return r
	}
	cases := []struct {
		what string
		row  store.ClaimSlackCardSweepRow
		want bool
	}{
		{"a status change", row("running", true, false, false, true), true},
		{"a terminal run", row("completed", true, false, false, false), true},
		{"an invalidated anchor", row("running", false, false, true, false), true},
		{"telemetry-only drift", row("running", true, false, false, false), false},
		{"thread work alone", row("running", false, true, false, false), false},
	}
	for _, tc := range cases {
		sw.queue(tc.row)
		e.sweep()
		got := rec.take()
		if tc.want {
			wantMarked(t, tc.what, got, e.id)
		} else if len(got) != 0 {
			t.Errorf("%s: the Home was marked %d times", tc.what, len(got))
		}
	}
}

// A replaced anchor marks the run: the Home must stop linking the old thread now, not when the next
// state change arrives.
func TestHomeMarker_AReplacedAnchorMarksTheRun(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.withPlan()
	e.steady("running")
	rec := &homeMarks{}
	e.n.SetHomeMarker(rec.mark)

	e.cl.slackID = "U2" // the owner relinked: the anchor's DM is no longer theirs
	e.publish("awaiting_approval")
	rec.take() // the state change's own mark
	e.writer() // the card writer invalidates the anchor and posts the replacement root
	if len(e.cl.invalidated) == 0 {
		t.Fatal("setup: the anchor was not invalidated")
	}
	wantMarked(t, "an invalidated anchor", rec.take(), e.id)
}

// The decision for the card marks that are not run changes: a link confirmation and a deadline wake
// mark the card, but the Home has nothing to refresh for them (a link change has its own hook, and a
// wake re-checks something an earlier mark already reported).
func TestHomeMarker_LinkConfirmationsAndWakesAreNotHomeChanges(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	rec := &homeMarks{}
	e.n.SetHomeMarker(rec.mark)

	e.cl.userRuns = []uuid.UUID{e.id}
	e.n.OnLinkConfirmed("U1")
	if e.marks()[e.id] == 0 {
		t.Fatal("setup: the link confirmation must mark the card")
	}
	e.writer()

	at := e.clk.now().Add(10 * time.Second)
	e.n.WakeAt(e.id, at, "deadline-1")
	e.clk.advance(11 * time.Second)
	if e.writer() != 1 {
		t.Fatal("setup: the wake must mark the card")
	}
	if got := rec.take(); len(got) != 0 {
		t.Errorf("%d Home marks from a link confirmation and a wake, want none", len(got))
	}
}

// PRD example 2, end to end through the notifier: while Home is open the run completes and Home
// republishes once, moving it to Finished; a dozen telemetry-only changes after that publish nothing.
func TestHomeMarker_PRDExample2_OneRepublishOnCompletionAndNoneForTelemetry(t *testing.T) {
	n := newWriterCardEnv(t, "running")
	e := newHPEnv(t)
	n.n.SetHomeMarker(e.pub.MarkRun)
	e.store.addRun(n.id, hpA, "issue")

	running := homeLive(2, 46)
	running.ID = n.id.String()
	finished := homeEnded(2, "completed", homeRead.Add(-time.Minute), homePR(12))
	finished.ID = n.id.String()
	before := HomeData{Runs: []apitypes.RunListItemDTO{running}, Usage: homeUsage(), ReadAt: homeRead}
	after := HomeData{Runs: []apitypes.RunListItemDTO{finished}, Usage: homeUsage(), ReadAt: homeRead}

	e.src.set(hpA, before)
	e.open("U1", "")
	e.drain()
	if got := e.slack.populated("U1"); len(got) != 1 || got[0].fp != hpFP(before) {
		t.Fatalf("setup: the open must publish R2 as running: %+v", got)
	}
	const finishedHeading = "Finished in the last 24 h"
	if v := e.slack.shown()[hpKey(hpInstall, "U1")].content; strings.Index(v, running.IssueTitle) > strings.Index(v, finishedHeading) {
		t.Fatal("setup: R2 is not above the Finished section")
	}

	// R2 completes.
	e.src.set(hpA, after)
	n.n.PublishState(n.id, "completed")
	e.run(homeSpacing + time.Second)
	pops := e.slack.populated("U1")
	if len(pops) != 2 || pops[1].fp != hpFP(after) {
		t.Fatalf("one completion must republish once with R2 finished: %+v", pops)
	}
	content := e.slack.shown()[hpKey(hpInstall, "U1")].content
	if heading, title := strings.Index(content, finishedHeading), strings.Index(content, finished.IssueTitle); heading < 0 || title < heading {
		t.Errorf("R2 must be listed under %q", finishedHeading)
	}

	// A dozen telemetry-only changes (activity, notes, usage) in the next minute.
	reads, owners, calls := e.src.readCount(), e.ownerReads(), len(e.slack.calls())
	for i := 0; i < 12; i++ {
		after.Usage.Last7Days.OutputTokens += 1000
		e.src.set(hpA, after)
		n.telemetry()
		e.run(5 * time.Second)
	}
	if e.src.readCount() != reads || e.ownerReads() != owners || len(e.slack.calls()) != calls {
		t.Errorf("telemetry-only changes caused %d Home reads, %d owner reads and %d publishes",
			e.src.readCount()-reads, e.ownerReads()-owners, len(e.slack.calls())-calls)
	}
}
