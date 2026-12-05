package slacksvc

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// The late-blank guard (#4930) marks a Slack id at every site that sends an unconditional empty
// view whose outcome may be ambiguous: the relink clear (home_late_clear_test.go), the link-prompt
// courtesy view and the bootstrap blank. These tests drive each of those sites, a 429 (definitely
// not applied, so no risk) and the 24 hour horizon.

// siteTriggers are refreshes that render the view the publisher already holds a fingerprint for.
func siteTriggers(runID uuid.UUID) []lateTrigger {
	return []lateTrigger{
		{"change refresh", func(e *hpEnv) {
			e.pub.MarkRun(runID)
			e.run(homeSpacing + time.Second)
		}},
		{"open without an event hash", func(e *hpEnv) {
			e.open("U1", "")
			e.run(homeSpacing + time.Second)
		}},
	}
}

func wantViewFP(t *testing.T, e *hpEnv, d HomeData, what string) {
	t.Helper()
	if e.view("U1") != "view" || e.slack.viewFP(hpInstall, "U1") != hpFP(d) {
		t.Fatalf("%s: Slack shows %q, want the populated view", what, e.view("U1"))
	}
}

func TestHomeLateClear_CourtesyLinkViewLandingLate(t *testing.T) {
	for _, tr := range siteTriggers(hpRun2) {
		t.Run(tr.name, func(t *testing.T) {
			e := newHPEnv(t)
			e.store.addRun(hpRun2, hpB, "issue")
			e.store.unlink("U1")
			e.slack.once(isEmpty, actErrLate) // the link prompt is lost in flight, delivered later
			e.open("U1", "")
			e.run(homeSpacing + time.Second)
			if len(e.slack.empties("U1")) != 1 {
				t.Fatalf("setup: want one link-prompt call, got %d", len(e.slack.empties("U1")))
			}

			e.store.link("U1", hpB, "gB2")
			e.open("U1", "")
			e.run(homeSpacing + time.Second)
			wantViewFP(t, e, hpData(2), "B's open after the lost link prompt")

			if !e.slack.applyLate(0) {
				t.Fatal("the link prompt was not applied late: Slack must apply a hashless request unconditionally")
			}
			if e.view("U1") != "link" {
				t.Fatalf("Slack shows %q after the late link prompt, want link", e.view("U1"))
			}
			tr.fire(e)
			wantViewFP(t, e, hpData(2), "an unchanged trigger after the late link prompt")
		})
	}
}

func TestHomeLateClear_BootstrapBlankLandingLate(t *testing.T) {
	for _, tr := range siteTriggers(hpRun1) {
		t.Run(tr.name, func(t *testing.T) {
			e := newHPEnv(t)
			e.store.addRun(hpRun1, hpA, "issue")
			e.slack.once(isEmpty, actErrLate) // the bootstrap blank is lost in flight, delivered later
			e.open("U1", "")
			e.run(homeSpacing + time.Second)
			if len(e.slack.populated("U1")) != 0 || len(e.slack.empties("U1")) != 1 {
				t.Fatalf("setup: the ambiguous bootstrap must end the open, got %d populated and %d empty calls",
					len(e.slack.populated("U1")), len(e.slack.empties("U1")))
			}

			e.open("U1", "")
			e.run(homeSpacing + time.Second)
			wantViewFP(t, e, hpData(1), "the open after the lost bootstrap")

			if !e.slack.applyLate(0) {
				t.Fatal("the bootstrap blank was not applied late: Slack must apply a hashless request unconditionally")
			}
			if e.view("U1") != "blank" {
				t.Fatalf("Slack shows %q after the late blank, want blank", e.view("U1"))
			}
			tr.fire(e)
			wantViewFP(t, e, hpData(1), "an unchanged trigger after the late bootstrap blank")
		})
	}
}

func TestHomeLateClear_RateLimitedClearLeavesNoRisk(t *testing.T) {
	for _, tr := range siteTriggers(hpRun2) {
		t.Run(tr.name, func(t *testing.T) {
			e := newHPEnv(t)
			e.store.addRun(hpRun2, hpB, "issue")
			e.open("U1", "")
			e.drain()
			if e.view("U1") != "view" {
				t.Fatalf("setup: Slack shows %q for A", e.view("U1"))
			}

			e.slack.once(isEmpty, actRateLimit) // answered 429: definitely not applied
			e.store.link("U1", hpB, "gB2")
			e.pub.LinkChanged([]string{"U1"}, hpA)
			e.run(2 * time.Minute) // the hook retry clears successfully
			if len(e.slack.empties("U1")) < 2 || e.view("U1") != "blank" {
				t.Fatalf("setup: want the 429 and a retry on U1, got %d empties, Slack shows %q", len(e.slack.empties("U1")), e.view("U1"))
			}

			e.open("U1", e.slack.hash("U1"))
			e.run(homeSpacing + time.Second)
			wantViewFP(t, e, hpData(2), "B's open after the retried clear")

			pops := len(e.slack.populated("U1"))
			tr.fire(e)
			if got := len(e.slack.populated("U1")); got != pops {
				t.Errorf("an unchanged trigger after a 429 clear published %d populated views, want it to skip", got-pops)
			}
		})
	}
}

func TestHomeLateClear_RepairsJustInsideTheHorizon(t *testing.T) {
	for _, tr := range lateTriggers {
		t.Run(tr.name, func(t *testing.T) {
			e := lateClearEnv(t, 23*time.Hour)
			if !e.slack.applyLate(0) {
				t.Fatal("clear #1 was not applied late")
			}
			if e.view("U1") != "blank" {
				t.Fatalf("Slack shows %q after the late clear, want blank", e.view("U1"))
			}
			tr.fire(e)
			wantBView(t, e, "an unchanged trigger 23 hours after the ambiguous clear")
		})
	}
}
