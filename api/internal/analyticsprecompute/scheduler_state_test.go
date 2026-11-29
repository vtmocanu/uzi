package analyticsprecompute

import (
	"context"
	"testing"
	"time"
)

// These tests read the scheduler's own section state and rotation index, which no public method
// exposes, so they are separate from the behavioural tests in scheduler_test.go.

func resumeOf(s *Scheduler) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeAt
}

func nextOf(s *Scheduler, i int) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states[i].nextAttempt
}

// resumeAt: after the budget ends a pass it is the first section that did not complete; otherwise
// it is the section after the first one that began building (wrapping around).
func TestResumeAtAfterEachKindOfPass(t *testing.T) {
	t.Run("budget spent in the first section that built: the next one", func(t *testing.T) {
		e, s := newMulti(t, "A", "B", "C")
		tight(s)
		newHarness(t, s)
		e.buildBy["A"] = untilBudget
		cycle(t, s, e)
		if got := resumeOf(s); got != 1 {
			t.Fatalf("resumeAt %d, want 1 (B, the first section that did not complete)", got)
		}
	})
	t.Run("budget spent in a later section: that section", func(t *testing.T) {
		e, s := newMulti(t, "A", "B", "C")
		tight(s)
		newHarness(t, s)
		e.buildBy["B"] = untilBudget
		cycle(t, s, e)
		if got := resumeOf(s); got != 1 {
			t.Fatalf("resumeAt %d, want 1 (B, budget spent)", got)
		}
	})
	t.Run("no budget stop: after the first section that began building", func(t *testing.T) {
		e, s := newMulti(t, "A", "B", "C")
		newHarness(t, s)
		cycle(t, s, e)
		if got := resumeOf(s); got != 1 {
			t.Fatalf("resumeAt %d, want 1", got)
		}
		cycle(t, s, e) // everything is fresh: nothing began, the start is unchanged
		if got := resumeOf(s); got != 1 {
			t.Fatalf("resumeAt %d after a pass with no build, want 1", got)
		}
	})
	t.Run("wraps around", func(t *testing.T) {
		e, s := newMulti(t, "A", "B")
		newHarness(t, s)
		*e.states["A"] = *freshPtr(t0)
		cycle(t, s, e) // only B builds
		if got := resumeOf(s); got != 0 {
			t.Fatalf("resumeAt %d, want 0 (B is the last section)", got)
		}
	})
}

// A busy section keeps a longer delay it already has: its next attempt is the later of that and a
// minute from the observation. The longer delay is planted from inside the lock attempt, the only
// way to give an eligible section one.
func TestBusyKeepsALongerExistingDelay(t *testing.T) {
	e, s := newEnv(t)
	newHarness(t, s)
	longer := t0.Add(30 * time.Minute)
	e.openFn = func(context.Context, string) (bool, error) {
		s.mu.Lock()
		s.states[0].nextAttempt = longer
		s.mu.Unlock()
		return false, nil
	}
	cycle(t, s, e)
	if got := nextOf(s, 0); !got.Equal(longer) {
		t.Fatalf("nextAttempt %v, want the longer existing %v", got, longer)
	}
	if len(e.recorded) != 0 {
		t.Fatalf("recorded %v", e.recorded)
	}
}
