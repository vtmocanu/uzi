package slacksvc

import (
	"testing"
	"time"
)

// A clear is an unconditional (hashless) empty view. When it times out Slack may still apply it
// late, over a populated view that was recorded after it (#4930). These tests drive that sequence
// on the publisher's fakes (home_publisher_test.go) and check that an unchanged refresh still
// repairs the blank instead of skipping on the held fingerprint.

// lateTrigger is a refresh that renders the same view the publisher already holds a fingerprint for.
type lateTrigger struct {
	name string
	fire func(e *hpEnv)
}

var lateTriggers = []lateTrigger{
	{"change refresh", func(e *hpEnv) {
		e.pub.MarkRun(hpRun2)
		e.run(homeSpacing + time.Second)
	}},
	{"open without an event hash", func(e *hpEnv) {
		e.open("U1", "")
		e.run(homeSpacing + time.Second)
	}},
}

// lateClearEnv takes U1 from A's populated Home to B's: the relink's clear #1 times out and is
// held by Slack, the hook retry succeeds, and B's populated view is acknowledged. waitBeforeB is
// how long the fake clock runs between the clears and B's open.
func lateClearEnv(t *testing.T, waitBeforeB time.Duration) *hpEnv {
	t.Helper()
	e := newHPEnv(t)
	e.store.addRun(hpRun2, hpB, "issue")
	e.open("U1", "")
	e.drain()
	if e.view("U1") != "view" {
		t.Fatalf("setup: Slack shows %q for A", e.view("U1"))
	}

	e.slack.once(isEmpty, actErrLate) // clear #1: lost in flight, delivered later
	e.store.link("U1", hpB, "gB2")
	e.pub.LinkChanged([]string{"U1"}, hpA)
	e.run(waitBeforeB) // the hook retry clears successfully
	if len(e.slack.empties("U1")) < 3 || e.view("U1") != "blank" {
		t.Fatalf("setup: want the late clear and a retry on U1, got %d empties, Slack shows %q", len(e.slack.empties("U1")), e.view("U1"))
	}

	e.open("U1", e.slack.hash("U1"))
	e.run(homeSpacing + time.Second)
	if e.view("U1") != "view" || e.slack.viewFP(hpInstall, "U1") != hpFP(hpData(2)) {
		t.Fatalf("setup: B's populated view is not up, Slack shows %q", e.view("U1"))
	}
	return e
}

func wantBView(t *testing.T, e *hpEnv, what string) {
	t.Helper()
	if e.view("U1") != "view" || e.slack.viewFP(hpInstall, "U1") != hpFP(hpData(2)) {
		t.Fatalf("%s: Slack shows %q, want B's populated view", what, e.view("U1"))
	}
}

func TestHomeLateClear_UnchangedRefreshRepairsALateBlank(t *testing.T) {
	for _, tr := range lateTriggers {
		t.Run(tr.name+"/issue sequence", func(t *testing.T) {
			e := lateClearEnv(t, time.Minute)
			if !e.slack.applyLate(0) {
				t.Fatal("clear #1 was not applied late: Slack must apply a hashless request unconditionally")
			}
			if e.view("U1") != "blank" {
				t.Fatalf("Slack shows %q after the late clear, want blank", e.view("U1"))
			}
			tr.fire(e)
			wantBView(t, e, "an unchanged refresh after the late blank")
		})
		t.Run(tr.name+"/intervening refresh", func(t *testing.T) {
			e := lateClearEnv(t, time.Minute)
			tr.fire(e) // succeeds while clear #1 is still pending
			wantBView(t, e, "the refresh before the late clear")
			if !e.slack.applyLate(0) {
				t.Fatal("clear #1 was not applied late")
			}
			if e.view("U1") != "blank" {
				t.Fatalf("Slack shows %q after the late clear, want blank", e.view("U1"))
			}
			tr.fire(e)
			wantBView(t, e, "the next unchanged refresh")
		})
		t.Run(tr.name+"/guard: no ambiguous empty publish skips", func(t *testing.T) {
			e := newHPEnv(t)
			e.store.addRun(hpRun1, hpA, "issue")
			e.open("U1", "")
			e.drain()
			pops, empties := len(e.slack.populated("U1")), len(e.slack.empties("U1"))
			e.advance(homeSpacing + time.Second)
			if tr.name == "change refresh" {
				e.pub.MarkRun(hpRun1)
				e.run(homeSpacing + time.Second)
			} else {
				tr.fire(e)
			}
			if got := len(e.slack.populated("U1")); got != pops {
				t.Errorf("an unchanged refresh published %d populated views", got-pops)
			}
			if got := len(e.slack.empties("U1")); got != empties {
				t.Errorf("an unchanged refresh published %d empty views", got-empties)
			}
		})
		t.Run(tr.name+"/expiry: after 24 hours the fingerprint skips again", func(t *testing.T) {
			// The documented limit: a late blank beyond the horizon is not repaired by an unchanged refresh.
			e := lateClearEnv(t, 25*time.Hour)
			pops := len(e.slack.populated("U1"))
			tr.fire(e)
			if got := len(e.slack.populated("U1")); got != pops {
				t.Errorf("an unchanged refresh past the horizon published %d populated views", got-pops)
			}
		})
	}
}
