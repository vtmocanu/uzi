package slacksvc

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// Tests for the App Home behaviours (PRD #4848) that mutation testing of the change and permalink code
// found no other test pinning. Each is written against the observable end state (what Slack was asked,
// what the store was read for), on the existing fakes; none looks inside the publisher except where
// the existing tests already do.

// installClientCalls is how many installation clients the publisher asked the fake poster for.
func (e *hpEnv) installClientCalls() int {
	e.slack.mu.Lock()
	defer e.slack.mu.Unlock()
	return len(e.slack.clients)
}

// A change queued for (owner, generation) refreshes only while the Slack id's link is exactly that
// pair. Each half is pinned alone: T12 and the relink test change the owner AND the generation
// together, so neither compare is exercised on its own there.
func TestHomeChange_AnyMoveOfTheOwnerOrTheGenerationAloneClearsInsteadOfRefreshing(t *testing.T) {
	cases := map[string]func(e *hpEnv){
		"the same owner re-confirmed (a new generation)": func(e *hpEnv) { e.store.link("U1", hpA, "gA2") },
		"another owner under the same generation":        func(e *hpEnv) { e.store.link("U1", hpB, "gA") },
	}
	for name, relink := range cases {
		t.Run(name, func(t *testing.T) {
			e := viewerEnv(t)
			e.src.set(hpA, hpData(40))
			e.pub.MarkRun(hpRun1)
			e.drain()
			if e.pub.changes.size() != 1 {
				t.Fatalf("setup: %d pending changes, want A's waiting out the spacing", e.pub.changes.size())
			}
			relink(e)
			readsA, readsB, pops, empties := e.src.readsOf(hpA), e.src.readsOf(hpB), len(e.slack.populated("U1")), len(e.slack.empties("U1"))
			e.run(homeSpacing + time.Second)

			if got := e.src.readsOf(hpA) - readsA + e.src.readsOf(hpB) - readsB; got != 0 {
				t.Errorf("%d Home reads for a Slack id whose link is not the one the change was queued for", got)
			}
			if got := len(e.slack.populated("U1")); got != pops {
				t.Errorf("%d populated views were published for a stale change", got-pops)
			}
			got := e.slack.empties("U1")
			if len(got) != empties+1 || got[len(got)-1].kind != "blank" {
				t.Errorf("the stale change must clear the Slack id with the neutral view: %+v", got)
			}
		})
	}
}

// A mark for a run whose owner never opened Home costs nothing: no installation client is even
// resolved for it (the viewer index is consulted before a change job exists).
func TestHomeChange_AMarkForANonViewerResolvesNoInstallationClient(t *testing.T) {
	e := viewerEnv(t)
	e.src.set(hpB, hpData(41))
	clients, calls, reads := e.installClientCalls(), len(e.slack.calls()), e.src.readCount()
	e.pub.MarkRun(hpRun2) // B never opened Home
	e.drain()
	if got := e.installClientCalls() - clients; got != 0 {
		t.Errorf("%d installation clients resolved for a mark that names no viewer", got)
	}
	if len(e.slack.calls()) != calls || e.src.readCount() != reads {
		t.Errorf("%d calls and %d reads for a mark that names no viewer", len(e.slack.calls())-calls, e.src.readCount()-reads)
	}
}

// A fill is asked for a bounded number of times even when Slack keeps refusing it: a 429 counts
// toward the refresh's allowance, so the retries end at the cap (the comment on runFill's 429 case).
func TestHomeLinks_AFillThatKeepsGettingRateLimitedIsAskedAtMostTheCapTimes(t *testing.T) {
	e := hpLinkEnv(t, hpData(5))
	e.slack.permaRule(anyPerma, perma429, -1, 30*time.Second)
	e.open("U1", "")
	e.run(time.Hour)
	if got := len(e.slack.permalinkCalls()); got != homeFillsPerRefresh {
		t.Errorf("%d chat.getPermalink calls against a Slack that always answers 429, want exactly the cap %d", got, homeFillsPerRefresh)
	}
}

// A 429 with no budget wired (the budget cannot hold the Retry-After) still waits the minimum
// backoff: the retry is not made at once.
func TestHomeLinks_ARateLimitedFillWithNoBudgetWaitsTheMinimumBackoff(t *testing.T) {
	e := hpLinkEnv(t, hpData(5), withoutBudget())
	e.slack.permaRule(anyPerma, perma429, 1, 30*time.Second)
	e.open("U1", "")
	e.drain()
	if got := len(e.slack.permalinkCalls()); got != 1 {
		t.Fatalf("%d chat.getPermalink calls right after a 429, want 1: the retry must wait", got)
	}
	e.run(homeBackoffMin + time.Second)
	calls := e.slack.permalinkCalls()
	if len(calls) != 2 || calls[1].at.Sub(calls[0].at) < homeBackoffMin {
		t.Errorf("the retry came %v after the 429 (calls %+v), want at least %v", calls[len(calls)-1].at.Sub(calls[0].at), calls, homeBackoffMin)
	}
}

// An anchor with no root_ts has no message to link to: nothing is asked of Slack for it.
func TestHomeLinks_AnAnchorWithNoRootTsIsNeverAskedFor(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	e := hpLinkEnv(t, data)
	e.store.setAnchor(run, "D1", "")
	e.open("U1", "")
	e.drain()
	e.later("U1")
	if got := len(e.slack.permalinkCalls()); got != 0 {
		t.Errorf("%d chat.getPermalink calls for an anchor with no root_ts", got)
	}
	if n := e.threadButtons("U1"); n != 0 {
		t.Errorf("%d thread buttons for an anchor with no root_ts", n)
	}
}

// A fill queued before an anchor move is dropped before its call: the call would be for a message
// the run no longer lives in, and its result could not be stored.
func TestHomeLinks_AFillWhoseAnchorMovedBeforeItsCallIsNotAskedFor(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	e := hpLinkEnv(t, data)
	prior := e.slack.onCall
	moved := false
	e.slack.onCall = func(c hpCall) {
		prior(c)
		if c.populated && !moved { // the anchor moves while the publish that queued the fill is in flight
			moved = true
			e.store.setAnchor(run, "D1", hpTS(55))
			e.pub.AnchorMoved(run)
		}
	}
	e.open("U1", "")
	e.drain()
	e.run(homeSpacing + time.Second)
	calls := e.slack.permalinkCalls()
	for _, c := range calls {
		if c.ts == hpTS(5) {
			t.Errorf("chat.getPermalink was asked for the anchor the run had left: %+v", calls)
			break
		}
	}
	if len(calls) != 1 || calls[0].ts != hpTS(55) {
		t.Errorf("only the new anchor's permalink must be asked for: %+v", calls)
	}
}

// The cache key names the whole anchor: with no eviction at all (no AnchorMoved), a permalink cached
// for one anchor is never served for another channel or root.
func TestHomeLinks_ACachedPermalinkIsNeverServedForADifferentAnchor(t *testing.T) {
	cases := map[string]func(e *hpEnv, run uuid.UUID){
		"another root in the same DM": func(e *hpEnv, run uuid.UUID) { e.store.setAnchor(run, "D1", hpTS(55)) },
		"the same root in another DM": func(e *hpEnv, run uuid.UUID) {
			e.verifier.set(hpA, "D9", "U1", VerdictMatch)
			e.store.setAnchor(run, "D9", hpTS(5))
		},
	}
	for name, move := range cases {
		t.Run(name, func(t *testing.T) {
			run, data := homeUUID(5), hpData(5)
			e := hpLinkEnv(t, data)
			e.open("U1", "")
			e.drain()
			e.later("U1")
			pops := e.slack.populated("U1")
			if len(pops) != 2 || pops[1].fp != hpWith(data, map[uuid.UUID]string{run: hpPermalink("D1", hpTS(5))}) {
				t.Fatalf("setup: the thread link was not published: %+v", pops)
			}
			calls := len(e.slack.permalinkCalls())
			move(e, run)
			e.later("U1")
			pops = e.slack.populated("U1")
			if len(pops) != 3 || pops[2].fp != hpFP(data) {
				t.Fatalf("the row must fall back to the web link until the new anchor's permalink is cached: %+v", pops)
			}
			if got := len(e.slack.permalinkCalls()); got != calls+1 {
				t.Errorf("%d new chat.getPermalink calls, want 1 for the new anchor", got-calls)
			}
		})
	}
}

// A denied chat.getPermalink admission (lost between the pre-check and the call, a race with another
// consumer of the bucket) is not an attempt and waits for the budget's wake: it is not retried by the
// very next step.
func TestHomeLinks_ADeniedFillCallWaitsForTheBudgetWakeNotTheNextStep(t *testing.T) {
	e := hpLinkEnv(t, hpData(5))
	e.slack.permaRule(anyPerma, permaDeny, 1, 0)
	e.open("U1", "")
	e.drain()
	if got := len(e.slack.permalinkCalls()); got != 0 || e.slack.permaDenied != 1 {
		t.Fatalf("%d calls and %d denials right after a denied admission, want 0 and 1: the retry must wait", got, e.slack.permaDenied)
	}
	e.run(homeBackoffMin + time.Second)
	if got := e.slack.permalinkCalls(); len(got) != 1 || got[0].outcome != "ok" {
		t.Errorf("the fill must be asked once its wake came: %+v", got)
	}
}

// A change job that is ready while an open for its Slack id is still pending is dropped: the open
// renders the current state, so the change makes no Home read of its own afterwards.
func TestHomeChange_AReadyChangeBehindAPendingOpenIsDroppedNotRunAfterIt(t *testing.T) {
	e := viewerEnv(t)
	e.advance(homeSpacing + time.Second)
	e.src.mu.Lock()
	e.src.err = errHPDB
	e.src.mu.Unlock()
	e.src.set(hpA, hpData(40))
	e.pub.MarkRun(hpRun1)
	e.drain() // the change's Home read fails: it backs off
	if e.pub.changes.size() != 1 {
		t.Fatalf("setup: %d pending changes, want the backed-off one", e.pub.changes.size())
	}
	e.src.mu.Lock()
	e.src.err = nil
	e.src.mu.Unlock()
	reads := e.src.readsOf(hpA)
	e.clock.Advance(time.Second)
	e.open("U1", e.slack.hash("U1")) // an open that has to wait out the spacing: still pending when the change is ready
	e.drain()
	e.run(2 * time.Minute)
	if got := e.src.readsOf(hpA) - reads; got != 1 {
		t.Errorf("%d Home reads of A after the failed one, want 1 (the open's): the change behind it must be dropped", got)
	}
	if got := e.slack.populated("U1"); got[len(got)-1].prio != PriorityStatus || got[len(got)-1].fp != hpFP(hpData(40)) {
		t.Errorf("the open must publish the latest state: %+v", got)
	}
}
