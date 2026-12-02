package slacksvc

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Change-triggered publishes (PRD #4848 module 3 trigger (b), D4), on the publisher's fakes
// (home_publisher_test.go): the viewer index, MarkRun, the change job's order, spacing and
// coalescing, T12's stale change refresh and T14's change job with a stale installation.

type hpRunInfo struct {
	owner uuid.UUID
	kind  string
}

type hpAnchor struct {
	channel, ts string
	invalidated bool
}

func (s *hpStore) addRun(id, owner uuid.UUID, kind string) {
	s.mu.Lock()
	s.runs[id] = hpRunInfo{owner: owner, kind: kind}
	s.mu.Unlock()
}

func (s *hpStore) setAnchor(run uuid.UUID, channel, ts string) {
	s.mu.Lock()
	s.anchors[run] = hpAnchor{channel: channel, ts: ts}
	s.mu.Unlock()
}

func (s *hpStore) invalidateAnchor(run uuid.UUID) {
	s.mu.Lock()
	a := s.anchors[run]
	a.invalidated = true
	s.anchors[run] = a
	s.mu.Unlock()
}

func (s *hpStore) dropAnchor(run uuid.UUID) {
	s.mu.Lock()
	delete(s.anchors, run)
	s.mu.Unlock()
}

func (s *hpStore) GetRunOwnerForSlackHome(ctx context.Context, id uuid.UUID) (store.GetRunOwnerForSlackHomeRow, error) {
	if err := s.enter(ctx, "GetRunOwnerForSlackHome"); err != nil {
		return store.GetRunOwnerForSlackHomeRow{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return store.GetRunOwnerForSlackHomeRow{}, pgx.ErrNoRows
	}
	return store.GetRunOwnerForSlackHomeRow{ID: id, UserID: r.owner, Kind: r.kind}, nil
}

// ListSlackHomeAnchors is the query's contract: the owner's runs only, live anchors only, never nil.
func (s *hpStore) ListSlackHomeAnchors(ctx context.Context, arg store.ListSlackHomeAnchorsParams) ([]store.ListSlackHomeAnchorsRow, error) {
	if err := s.enter(ctx, "ListSlackHomeAnchors"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.anchorQuery = append(s.anchorQuery, append([]uuid.UUID(nil), arg.RunIds...))
	out := []store.ListSlackHomeAnchorsRow{}
	for _, id := range arg.RunIds {
		r, ok := s.runs[id]
		a, has := s.anchors[id]
		if !ok || r.owner != arg.UserID || !has || a.invalidated {
			continue
		}
		out = append(out, store.ListSlackHomeAnchorsRow{RunID: id, ChannelID: a.channel, RootTs: a.ts})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunID.String() < out[j].RunID.String() })
	return out, nil
}

// ---- helpers ---------------------------------------------------------------------------------

var (
	hpRun1 = homeUUID(1) // a run of hpA
	hpRun2 = homeUUID(2) // a run of hpB
	hpRun3 = homeUUID(3) // a run of hpC
)

// viewerEnv is an environment where U1 (owner A) and U3 (owner C) opened Home and show a populated
// view, and runs 1 and 3 belong to them (run 2 to B, who never opened Home). C keeps the viewer
// index non-empty when a test removes A, so a mark still goes to the store.
func viewerEnv(t *testing.T, opts ...func(*hpOpts)) *hpEnv {
	t.Helper()
	e := newHPEnv(t, opts...)
	e.store.addRun(hpRun1, hpA, "issue")
	e.store.addRun(hpRun2, hpB, "issue")
	e.store.addRun(hpRun3, hpC, "issue")
	e.open("U1", "")
	e.open("U3", "")
	e.drain()
	if len(e.slack.populated("U1")) != 1 || len(e.slack.populated("U3")) != 1 {
		t.Fatalf("setup: U1 has %d populated views and U3 %d, want 1 each", len(e.slack.populated("U1")), len(e.slack.populated("U3")))
	}
	return e
}

// ownerReads is how many GetRunOwnerForSlackHome reads were made: a mark that went through to the
// store.
func (e *hpEnv) ownerReads() int { return e.store.count("GetRunOwnerForSlackHome") }

// markAndSettle marks run and lets the publisher serve it, past the spacing, so a change that waited
// for it has published.
func (e *hpEnv) markAndSettle(run uuid.UUID) {
	e.t.Helper()
	e.pub.MarkRun(run)
	e.run(homeSpacing + time.Second)
}

// wantNoChangePublish marks run and requires that A's Home was neither read nor published to.
func (e *hpEnv) wantNoChangePublish(why string) {
	e.t.Helper()
	pops, reads := len(e.slack.populated("U1")), e.src.readsOf(hpA)
	e.src.set(hpA, hpData(90))
	e.markAndSettle(hpRun1)
	if got := len(e.slack.populated("U1")); got != pops {
		e.t.Errorf("%s: %d populated views were published", why, got-pops)
	}
	if got := e.src.readsOf(hpA); got != reads {
		e.t.Errorf("%s: A's Home was read %d times", why, got-reads)
	}
}

// ---- the viewer index (D4) ---------------------------------------------------------------------

func TestHomeChange_PublishesForAnOwnerWhoOpenedHome(t *testing.T) {
	e := viewerEnv(t)
	e.src.set(hpA, hpData(40))
	e.markAndSettle(hpRun1)

	pops := e.slack.populated("U1")
	if len(pops) != 2 || pops[1].fp != hpFP(hpData(40)) {
		t.Fatalf("a change to the viewer's run must republish their Home: %+v", pops)
	}
	if pops[1].prio != PriorityTelemetry {
		t.Errorf("a change publish is Telemetry priority, got %v", pops[1].prio)
	}
	if pops[1].reqHash != pops[0].newHash {
		t.Errorf("a change publish is conditional on the hash of the view it replaces: %+v", pops[1])
	}
	if got := len(e.slack.empties("U1")); got != 1 {
		t.Errorf("%d empty views: only the open's bootstrap is expected", got)
	}
	if got := len(e.slack.populated("U3")); got != 1 {
		t.Errorf("another viewer's Home was published to: %d populated views", got)
	}
}

func TestHomeChange_NobodyHasOpenedHomeSoNothingIsReadOrPublished(t *testing.T) {
	e := newHPEnv(t)
	e.store.addRun(hpRun1, hpA, "issue")
	e.pub.MarkRun(hpRun1)
	e.run(time.Minute)
	if e.ownerReads() != 0 || len(e.slack.calls()) != 0 || e.src.readCount() != 0 {
		t.Errorf("a mark with no viewer made %d owner reads, %d calls, %d Home reads", e.ownerReads(), len(e.slack.calls()), e.src.readCount())
	}
}

// Restart: the viewer index is process-local, so a fresh publisher over the same ledger publishes
// nothing for a change until the owner opens Home again.
func TestHomeChange_ARestartForgetsTheViewersUntilTheyOpenAgain(t *testing.T) {
	e := viewerEnv(t)
	e.restart()
	e.drain() // the startup pass
	pops, reads, owners := len(e.slack.populated("U1")), e.src.readsOf(hpA), e.ownerReads()

	e.src.set(hpA, hpData(40))
	e.markAndSettle(hpRun1)
	if got := len(e.slack.populated("U1")); got != pops || e.src.readsOf(hpA) != reads || e.ownerReads() != owners {
		t.Fatalf("a change after a restart published %d, read %d Homes and %d owners: nothing may happen until the owner opens Home",
			got-pops, e.src.readsOf(hpA)-reads, e.ownerReads()-owners)
	}

	e.open("U1", e.slack.hash("U1"))
	e.drain()
	e.src.set(hpA, hpData(41))
	e.markAndSettle(hpRun1)
	if got := e.slack.populated("U1"); got[len(got)-1].fp != hpFP(hpData(41)) {
		t.Errorf("after the open the owner's changes publish again: %+v", got)
	}
}

func TestHomeChange_OtherOwnersUnlistedKindsAndGoneRunsPublishNothing(t *testing.T) {
	e := viewerEnv(t)
	chat, gone := homeUUID(4), homeUUID(5)
	e.store.addRun(chat, hpA, "chat") // a kind the Runs page never lists
	e.src.set(hpA, hpData(40))
	e.src.set(hpB, hpData(41))
	calls, reads := len(e.slack.calls()), e.src.readCount()

	for _, run := range []uuid.UUID{hpRun2, chat, gone} { // B never opened Home; a chat; no such run
		e.markAndSettle(run)
	}
	if len(e.slack.calls()) != calls || e.src.readCount() != reads {
		t.Errorf("%d calls and %d Home reads for marks that name no viewer's listed run", len(e.slack.calls())-calls, e.src.readCount()-reads)
	}
	if warns := warnLines(e.logs.String()); len(warns) != 0 {
		t.Errorf("a gone run is a stale mark, not a warning: %v", warns)
	}
}

func TestHomeViewers_SetOnlyAfterADefiniteSuccess(t *testing.T) {
	e := newHPEnv(t)
	e.store.addRun(hpRun1, hpA, "issue")
	e.store.addRun(hpRun3, hpC, "issue")
	e.open("U3", "") // another viewer, so a mark reaches the store
	e.drain()
	e.slack.once(func(c hpCall) bool { return c.populated && c.slack == "U1" }, actErrApplied) // Slack may or may not have applied it
	e.open("U1", "")
	e.drain()
	if got := e.slack.populated("U1"); len(got) != 1 || got[0].outcome != "error-applied" {
		t.Fatalf("setup: %+v", got)
	}
	e.wantNoChangePublish("after an ambiguous publish")

	e.open("U1", e.slack.hash("U1"))
	e.run(homeSpacing + time.Second)
	if got := e.slack.populated("U1"); got[len(got)-1].outcome != "applied" {
		t.Fatalf("setup: the retry did not succeed: %+v", got)
	}
	e.src.set(hpA, hpData(40))
	e.markAndSettle(hpRun1)
	if got := e.slack.populated("U1"); got[len(got)-1].fp != hpFP(hpData(40)) {
		t.Errorf("after a definite success the owner's changes publish: %+v", got)
	}
}

func TestHomeViewers_RemovedByAPerformedClear(t *testing.T) {
	e := viewerEnv(t)
	e.revoke("U1", hpA) // the link ends: the hook clear sends the link view
	e.drain()
	if got := e.slack.empties("U1"); got[len(got)-1].kind != "link" {
		t.Fatalf("setup: the clear did not go out: %+v", got)
	}
	e.store.link("U1", hpA, "gA") // the same link is back, so only the index can stop a change from publishing
	e.wantNoChangePublish("after a performed clear")
}

func TestHomeViewers_KeptWhenARecheckedClearIsDropped(t *testing.T) {
	e := viewerEnv(t)
	empties := len(e.slack.empties("U1"))
	e.pub.LinkChanged([]string{"U1"}, hpA) // a hook for a link that did not change: the recheck finds it owned
	e.drain()
	if got := len(e.slack.empties("U1")); got != empties {
		t.Fatalf("setup: the clear was not dropped: %d new empty views", got-empties)
	}
	e.src.set(hpA, hpData(40))
	e.markAndSettle(hpRun1)
	if got := e.slack.populated("U1"); len(got) != 2 || got[1].fp != hpFP(hpData(40)) {
		t.Errorf("a dropped clear left the viewer's Home alone, so its changes still publish: %+v", got)
	}
}

// An open whose render is the one Slack already shows (the fingerprint skip) makes the owner a viewer
// all the same: the index forgets owners (an eviction, here), and an owner who opens Home again must
// get their changes published although no publish was needed to show them the view.
func TestHomeViewers_AnOpenOfAnUnchangedRenderSetsTheViewer(t *testing.T) {
	e := viewerEnv(t, withoutBudget())
	for i := 0; i < homeViewerCap; i++ { // other owners fill the index to its cap: A, the oldest, is evicted
		owner, slackID := homeUUID(1000+i), fmt.Sprintf("UV%d", i)
		e.store.link(slackID, owner, "g")
		e.src.set(owner, hpData(i%90+10))
		e.pub.OpenedBy(slackID, "", e.slack.key, e.clock.at())
	}
	e.drain()
	if _, ok := e.pub.viewers.get(hpA); ok {
		t.Fatal("setup: A is still in the viewer index")
	}
	pops := len(e.slack.populated("U1"))
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1")) // the render has not changed
	e.drain()
	if got := len(e.slack.populated("U1")); got != pops {
		t.Fatalf("setup: the open republished an unchanged render (%d new views)", got-pops)
	}

	e.src.set(hpA, hpData(40))
	e.markAndSettle(hpRun1)
	if got := e.slack.populated("U1"); len(got) != pops+1 || got[len(got)-1].fp != hpFP(hpData(40)) {
		t.Errorf("an owner who opened Home again must get their changes published: %+v", got)
	}
}

// One viewer entry per Slack id: when the id is relinked to B and B's Home goes out, A's entry for it is
// gone, so a later mark for A's run neither resolves to a change for the id nor takes over B's pending
// change. The ledger row is retired (another replica cleared it), so B's publish needs no clear first
// and the index is the only place A could linger.
func TestHomeViewers_ARelinkedSlackIdKeepsOnlyTheNewOwnersEntry(t *testing.T) {
	e := viewerEnv(t)
	e.store.mu.Lock()
	e.store.rows[hpKey(hpInstall, "U1")].hasRunData = false
	e.store.mu.Unlock()
	e.store.link("U1", hpB, "gB2") // relinked with no hook
	e.src.set(hpB, hpData(60))
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	pops := e.slack.populated("U1")
	if last := pops[len(pops)-1]; last.fp != hpFP(hpData(60)) {
		t.Fatalf("setup: B's Home was not published: %+v", pops)
	}
	if _, ok := e.pub.viewers.get(hpA); ok || e.pub.viewers.size() != 2 {
		t.Errorf("%d viewers, A still among them: %v; want B's entry and C's only", e.pub.viewers.size(), ok)
	}

	// B's change is pending when a mark for A's run arrives: it must stay B's.
	bRun := homeUUID(7)
	e.store.addRun(bRun, hpB, "issue")
	e.src.set(hpB, hpData(61))
	empties, aReads := len(e.slack.empties("U1")), e.src.readsOf(hpA)
	e.pub.MarkRun(bRun)
	e.pub.MarkRun(hpRun1)
	e.run(homeSpacing + time.Second)

	if got := e.slack.populated("U1"); len(got) != len(pops)+1 || got[len(got)-1].fp != hpFP(hpData(61)) {
		t.Errorf("B's change must publish, whoever else was marked: %+v", got)
	}
	if got := len(e.slack.empties("U1")) - empties; got != 0 {
		t.Errorf("%d empty views for a Slack id that B owns", got)
	}
	if got := e.src.readsOf(hpA) - aReads; got != 0 {
		t.Errorf("A's Home was read %d times for a Slack id that is B's now", got)
	}
}

func TestHomeViewers_RemovedByACourtesyView(t *testing.T) {
	e := viewerEnv(t)
	// The ledger no longer shows run data for U1 (a retired row) and the link is gone: an open then
	// gets the courtesy link view, which makes the Slack id no viewer.
	e.store.mu.Lock()
	e.store.rows[hpKey(hpInstall, "U1")].hasRunData = false
	e.store.mu.Unlock()
	e.store.unlink("U1")
	e.advance(homeSpacing)
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	if got := e.slack.empties("U1"); got[len(got)-1].kind != "link" {
		t.Fatalf("setup: no courtesy view: %+v", got)
	}
	e.store.link("U1", hpA, "gA")
	e.wantNoChangePublish("after a courtesy view")
}

func TestHomeViewers_RemovedByAFenceFailure(t *testing.T) {
	e := viewerEnv(t)
	e.store.fenceNoRows = true // the link moved between the resolve and the fence
	e.advance(homeSpacing)
	e.src.set(hpA, hpData(40))
	e.open("U1", e.slack.hash("U1"))
	e.run(2 * time.Minute) // the handoff gives up after its bounded rounds
	e.store.fenceNoRows = false
	e.wantNoChangePublish("after a fence failure")
}

func TestHomeViewers_RemovedByAHashConflict(t *testing.T) {
	// One conflict is re-run and the successful send sets the entry again: the owner is a viewer.
	e := viewerEnv(t)
	e.advance(homeSpacing)
	e.slack.once(func(c hpCall) bool { return c.populated && c.slack == "U1" }, actConflict)
	e.src.set(hpA, hpData(40))
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	e.src.set(hpA, hpData(41))
	e.markAndSettle(hpRun1)
	if got := e.slack.populated("U1"); got[len(got)-1].fp != hpFP(hpData(41)) {
		t.Fatalf("setup: after one conflict and a retry the owner must be a viewer: %+v", got)
	}

	// Two conflicts in a row give up with no send: Slack's view is not what we think, so the entry
	// is gone.
	e = viewerEnv(t)
	e.advance(homeSpacing)
	e.slack.rule(func(c hpCall) bool { return c.populated && c.slack == "U1" }, actConflict, 2, 0)
	e.src.set(hpA, hpData(40))
	e.open("U1", e.slack.hash("U1"))
	e.drain()
	e.wantNoChangePublish("after a hash conflict")
}

func TestHomeViewers_RemovedByAnInstallationChange(t *testing.T) {
	e := viewerEnv(t)
	e.slack.setKey("E2|T2|A2")
	// An open for the new installation binds it, which forgets every viewer of the old one.
	e.pub.OpenedBy("U2", "", "E2|T2|A2", e.clock.at())
	e.drain()
	if e.pub.viewers.size() != 1 { // U2, now a viewer of the new installation
		t.Fatalf("%d viewers after the installation change, want only the new one", e.pub.viewers.size())
	}
	e.wantNoChangePublish("after an installation change")
}

func TestHomeViewers_AreBoundedAndTheOldestIsEvicted(t *testing.T) {
	e := newHPEnv(t, withoutBudget())
	n := homeViewerCap + 1
	owners := make([]uuid.UUID, n)
	for i := range owners {
		owners[i] = homeUUID(1000 + i)
		slackID := fmt.Sprintf("UV%d", i)
		e.store.link(slackID, owners[i], "g")
		e.store.addRun(homeUUID(5000+i), owners[i], "issue")
		e.src.set(owners[i], hpData(i%90+10))
		e.pub.OpenedBy(slackID, "", e.slack.key, e.clock.at())
	}
	e.drain()
	if got := e.pub.viewers.size(); got != homeViewerCap {
		t.Fatalf("%d viewers, want the cap %d", got, homeViewerCap)
	}

	// The first owner is the oldest and was evicted: a change for them is resolved and dropped.
	before := e.ownerReads()
	e.src.set(owners[0], hpData(7))
	e.pub.MarkRun(homeUUID(5000))
	e.run(homeSpacing + time.Second)
	if got := e.ownerReads() - before; got != 1 {
		t.Fatalf("the mark was not resolved: %d owner reads", got)
	}
	if len(e.slack.populated("UV0")) != 1 {
		t.Error("an evicted viewer was published to")
	}
	// The newest owner is still a viewer.
	last := fmt.Sprintf("UV%d", n-1)
	e.src.set(owners[n-1], hpData(7))
	e.pub.MarkRun(homeUUID(5000 + n - 1))
	e.run(homeSpacing + time.Second)
	if got := e.slack.populated(last); len(got) != 2 {
		t.Errorf("the newest viewer's change was not published: %d populated views", len(got))
	}
}

// ---- MarkRun ----------------------------------------------------------------------------------

func TestHomeMarks_AreDeduplicatedAndBounded(t *testing.T) {
	e := newHPEnv(t)
	id := uuid.New()
	for i := 0; i < 5; i++ {
		e.pub.MarkRun(id)
	}
	if got := e.pub.marks.size(); got != 1 {
		t.Fatalf("%d pending marks for one run, want 1", got)
	}
	e.pub.MarkRun(uuid.Nil)
	for i := 0; i < homeInputCap+10; i++ {
		e.pub.MarkRun(uuid.New())
	}
	if got := e.pub.marks.size(); got != homeInputCap {
		t.Errorf("%d pending marks, want the bound %d", got, homeInputCap)
	}
	// The run marked five times holds one place, so 1 + (cap + 10) distinct ids overflow by 11.
	if e.pub.markDrops != 11 {
		t.Errorf("%d marks counted as dropped, want 11", e.pub.markDrops)
	}
	e.drain() // no viewer: every mark ends at the index, with no store read
	if e.pub.marks.size() != 0 || e.ownerReads() != 0 {
		t.Errorf("%d marks left, %d owner reads: with no viewer a mark costs nothing", e.pub.marks.size(), e.ownerReads())
	}
	if !strings.Contains(e.logs.String(), "marks dropped") {
		t.Error("the overflow must be reported at Debug")
	}
}

// MarkRun and AnchorMoved only enqueue: they are callable from any goroutine while the publisher runs.
// The publisher drains on one goroutine of its own, as Run does, while eight others mark and move
// anchors, so under -race this exercises the mark queue's lock against the publisher, and the
// permalink cache's lock among the markers (the publisher's own cache use does not overlap them).
// No mark is dropped (the burst is far below the bound), nothing warns or panics, and the viewer's
// change still publishes once the burst is over.
func TestHomeMarks_AreSafeFromManyGoroutines(t *testing.T) {
	run := homeUUID(5)
	e := hpLinkEnv(t, hpData(5))
	e.open("U1", "")
	e.drain() // A is a viewer, and the fill cached run 5's permalink
	e.store.addRun(homeUUID(6), hpA, "issue")
	e.store.setAnchor(homeUUID(6), "D1", hpTS(6))
	e.src.set(hpA, hpData(6)) // the state the change must publish
	pops, owners := len(e.slack.populated("U1")), e.ownerReads()

	// The drainer stops between steps, never by cancelling a job that is in flight.
	var stopped atomic.Bool
	defer stopped.Store(true)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for !stopped.Load() {
			if !e.pub.step(e.ctx) {
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()

	const perGoroutine = 200
	var stalled atomic.Bool
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				e.pub.MarkRun(uuid.New())
				e.pub.AnchorMoved(run)
				if i == perGoroutine/2 {
					// Half the burst waits for the publisher to resolve a mark, so the rest is made while it drains.
					limit := time.Now().Add(10 * time.Second)
					for e.ownerReads() == owners && time.Now().Before(limit) {
						time.Sleep(100 * time.Microsecond)
					}
					if e.ownerReads() == owners {
						stalled.Store(true)
					}
				}
			}
		}()
	}
	wg.Wait()
	if stalled.Load() {
		t.Error("the publisher resolved no mark while the marks were being made")
	}

	e.clock.Advance(homeSpacing + time.Second) // the viewer's change was waiting out the spacing
	for limit := time.Now().Add(10 * time.Second); len(e.slack.populated("U1")) == pops && time.Now().Before(limit); {
		time.Sleep(time.Millisecond)
	}
	stopped.Store(true)
	<-drained
	e.drain()

	if got := e.pub.markDrops; got != 0 {
		t.Errorf("%d marks were dropped by a burst far below the bound", got)
	}
	if got := e.pub.marks.size(); got != 0 {
		t.Errorf("%d marks left pending after the publisher drained", got)
	}
	if got := e.slack.populated("U1"); len(got) != pops+1 || got[len(got)-1].fp != hpFP(hpData(6)) {
		t.Errorf("the viewer's change must publish once, after the burst: %+v", got)
	}
	logs := e.logs.String()
	if warns := warnLines(logs); len(warns) != 0 || strings.Contains(logs, "panicked") {
		t.Errorf("the burst made the publisher warn or panic: %v", warns)
	}
}

// ---- the change job ----------------------------------------------------------------------------

// 12 changes inside 10 s are one publish, of the latest state.
func TestHomeChange_TwelveChangesInTenSecondsAreOnePublish(t *testing.T) {
	e := viewerEnv(t)
	t0 := e.clock.at()
	reads := e.src.readsOf(hpA)
	for i := 0; i < 12; i++ {
		e.src.set(hpA, hpData(30+i))
		e.pub.MarkRun(hpRun1)
		e.drain()
		e.clock.Advance(800 * time.Millisecond)
	}
	e.run(15 * time.Second)

	pops := e.slack.populated("U1")
	if len(pops) != 2 {
		t.Fatalf("%d publishes for 12 changes inside 10 s, want the open's and one coalesced: %+v", len(pops), pops)
	}
	if !pops[1].at.Equal(t0.Add(homeSpacing)) {
		t.Errorf("the coalesced publish went out at +%v, want +10 s", pops[1].at.Sub(t0))
	}
	if pops[1].fp != hpFP(hpData(41)) {
		t.Error("the coalesced publish must carry the latest state")
	}
	if got := e.src.readsOf(hpA) - reads; got != 1 {
		t.Errorf("%d Home reads for the 12 changes, want 1", got)
	}
}

// An identical render makes no publish (the fingerprint skip), but does read the Home once.
func TestHomeChange_AnUnchangedRenderIsSkipped(t *testing.T) {
	e := viewerEnv(t)
	reads := e.src.readsOf(hpA)
	e.markAndSettle(hpRun1)
	if got := len(e.slack.populated("U1")); got != 1 {
		t.Errorf("%d populated views, want no republish of an identical render", got)
	}
	if got := e.src.readsOf(hpA); got != reads+1 {
		t.Errorf("%d Home reads for the change, want 1", got-reads)
	}
}

// link-change empty views > opens > change-triggered publishes.
func TestHomeChange_RunsAfterClearsAndOpens(t *testing.T) {
	e := viewerEnv(t)
	e.open("U2", "")
	e.drain()
	e.src.set(hpA, hpData(40))
	e.advance(homeSpacing + time.Second)
	mark := len(e.slack.calls())

	e.pub.MarkRun(hpRun1) // a change for U1
	e.open("U4", "")      // an open
	e.store.link("U4", homeUUID(104), "gD")
	e.src.set(homeUUID(104), hpData(4))
	e.revoke("U2", hpB) // a link change
	e.drain()

	var order []string
	for _, c := range e.slack.calls()[mark:] {
		order = append(order, fmt.Sprintf("%s:%s:%v", c.slack, c.kind, c.prio))
	}
	want := []string{
		"U2:link:" + fmt.Sprint(PriorityDecision), // the hook clear
		"U4:blank:" + fmt.Sprint(PriorityStatus),  // the open
		"U4:view:" + fmt.Sprint(PriorityStatus),
		"U1:view:" + fmt.Sprint(PriorityTelemetry), // the change
	}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Errorf("order of views.publish calls\n got %v\nwant %v", order, want)
	}
}

// A change never replaces or downgrades a pending open for the same Slack id: the open renders the
// current state, at its own priority, and the change is not queued behind it.
func TestHomeChange_NeverReplacesOrDowngradesAPendingOpen(t *testing.T) {
	e := viewerEnv(t)
	e.src.set(hpA, hpData(40))
	e.pub.MarkRun(hpRun1)
	e.drain() // the change waits out the spacing
	if e.pub.changes.size() != 1 {
		t.Fatalf("setup: %d pending changes", e.pub.changes.size())
	}
	e.src.set(hpA, hpData(41))
	e.open("U1", e.slack.hash("U1")) // an open for the same Slack id arrives while it waits
	e.run(homeSpacing + time.Second)
	pops := e.slack.populated("U1")
	if len(pops) != 2 || pops[1].prio != PriorityStatus || pops[1].fp != hpFP(hpData(41)) {
		t.Fatalf("the open must publish once, at its own priority, with the latest state: %+v", pops)
	}

	// An open that is still pending when the mark is resolved (it waits out the spacing): the change
	// is not queued at all.
	e.run(time.Minute) // the first change (read, same render, no publish) is out of the way
	if e.pub.changes.size() != 0 {
		t.Fatalf("setup: %d pending changes", e.pub.changes.size())
	}
	e.src.set(hpA, hpData(42))
	e.open("U1", e.slack.hash("U1"))
	e.drain() // publishes at once
	e.src.set(hpA, hpData(43))
	e.open("U1", e.slack.hash("U1"))
	e.drain() // too soon: waits out the spacing
	e.pub.MarkRun(hpRun1)
	e.drain()
	if got := e.pub.changes.size(); got != 0 {
		t.Errorf("%d change jobs queued behind a pending open", got)
	}
	e.run(homeSpacing + time.Second)
	if got := e.slack.populated("U1"); got[len(got)-1].prio != PriorityStatus || got[len(got)-1].fp != hpFP(hpData(43)) {
		t.Errorf("the pending open must be the publish that carries the latest state: %+v", got)
	}
}

// A change queued for owner A whose Slack id was relinked to B is not a refresh of anything: the
// link is not A's, so A's Home is not read and nothing is published; the Slack id is cleared instead,
// as every link change clears it.
func TestHomeChange_ARelinkedSlackIdIsClearedNotRefreshed(t *testing.T) {
	e := viewerEnv(t)
	e.src.set(hpA, hpData(40))
	e.pub.MarkRun(hpRun1)
	e.drain()
	if e.pub.changes.size() != 1 {
		t.Fatalf("setup: %d pending changes, want A's waiting out the spacing", e.pub.changes.size())
	}
	e.store.link("U1", hpB, "gB2") // relinked with no hook and no open: the change is the first to notice
	reads, readsB, pops := e.src.readsOf(hpA), e.src.readsOf(hpB), len(e.slack.populated("U1"))
	e.run(homeSpacing + time.Second)

	if got := e.src.readsOf(hpA) - reads; got != 0 {
		t.Errorf("A's Home was read %d times for a Slack id that is B's now", got)
	}
	if got := e.src.readsOf(hpB) - readsB; got != 0 {
		t.Errorf("B's Home was read %d times by a change that was queued for A: only B's own open or change may read it", got)
	}
	if got := len(e.slack.populated("U1")); got != pops {
		t.Errorf("%d populated views were published for a stale change", got-pops)
	}
	if got := e.slack.empties("U1"); got[len(got)-1].kind != "blank" {
		t.Errorf("A's run data must be replaced by the neutral view: %+v", got)
	}
}

// T12: S is relinked to B and B's Home is published; a change refresh for A that was queued before
// the relink then finds the link is not A's and sends no empty view (the recheck sees B's row owned
// by the current link), and B stays a viewer. Through the public seams an open pending for the
// Slack id drops a change before it runs, so the job is queued directly, as it would have been
// before the relink.
func TestHomeChange_StaleChangeRefreshAfterARelinkSendsNoEmptyViewAndKeepsTheNewViewer(t *testing.T) { // T12
	e := viewerEnv(t)
	e.store.link("U1", hpB, "gB2") // the linker relinks the Slack id: its hook clears A's Home, then B opens
	e.pub.LinkChanged([]string{"U1"}, hpA)
	e.src.set(hpB, hpData(60))
	e.open("U1", e.slack.hash("U1"))
	e.run(2 * time.Minute)
	pops := e.slack.populated("U1")
	if last := pops[len(pops)-1]; last.fp != hpFP(hpData(60)) {
		t.Fatalf("setup: B's Home was not published: %+v", pops)
	}

	empties, reads, aReads := len(e.slack.empties("U1")), e.src.readCount(), e.src.readsOf(hpA)
	e.pub.queueChange(hpA, homeViewer{install: hpInstall, slack: "U1", gen: "gA"}) // A's change, from before the relink
	e.run(homeSpacing + time.Second)

	if got := len(e.slack.empties("U1")) - empties; got != 0 {
		t.Errorf("%d empty views after the stale change, want none", got)
	}
	if got := e.src.readsOf(hpA) - aReads; got != 0 {
		t.Errorf("the stale change read A's Home %d times", got)
	}
	if got := e.src.readCount() - reads; got != 0 {
		t.Errorf("%d Home reads for a change that is not for the current link", got)
	}
	if got := len(e.slack.populated("U1")); got != len(pops) {
		t.Error("the stale change published")
	}
	// B is still a viewer.
	e.store.addRun(homeUUID(7), hpB, "issue")
	e.src.set(hpB, hpData(61))
	e.markAndSettle(homeUUID(7))
	if got := e.slack.populated("U1"); got[len(got)-1].fp != hpFP(hpData(61)) {
		t.Errorf("B's viewer entry did not survive A's stale change: %+v", got)
	}
}

// T14: a change job whose installation is not the bound one is dropped before any resolve, read or
// publish, and the installation change takes every viewer with it.
func TestHomeChange_AJobBuiltForAnotherInstallationIsDroppedBeforeAnyRead(t *testing.T) { // T14
	e := viewerEnv(t)
	e.src.set(hpA, hpData(40))
	e.pub.MarkRun(hpRun1)
	e.drain() // the change waits out the spacing, built for hpInstall
	if e.pub.changes.size() != 1 {
		t.Fatalf("setup: %d pending changes", e.pub.changes.size())
	}
	resolves, reads, calls, resets := e.store.count("ResolveSlackHomeLink"), e.src.readCount(), len(e.slack.calls()), e.resetCount()

	e.slack.setKey("E2|T2|A2") // the bot token now belongs to another installation
	e.run(homeSpacing + time.Second)

	if got := e.store.count("ResolveSlackHomeLink") - resolves; got != 0 {
		t.Errorf("%d link resolves for a job built for another installation", got)
	}
	if got := e.src.readCount() - reads; got != 0 {
		t.Errorf("%d Home reads for a job built for another installation", got)
	}
	if got := len(e.slack.calls()) - calls; got != 0 {
		t.Errorf("%d views.publish calls for a job built for another installation", got)
	}
	if got := e.resetCount() - resets; got != 1 {
		t.Errorf("the installation change must reset the delivery verifier once, got %d", got)
	}
	if e.pub.changes.size() != 0 {
		t.Error("the job was kept")
	}
	if e.pub.viewers.size() != 0 {
		t.Errorf("%d viewers survived the installation change", e.pub.viewers.size())
	}
}

// No bot token: a change is dropped like an open. Nothing spins and nothing warns.
func TestHomeChange_WithNoBotTokenIsQuiet(t *testing.T) {
	e := viewerEnv(t)
	e.slack.mu.Lock()
	e.slack.instErr = ErrSlackBotTokenNotConfigured
	e.slack.mu.Unlock()
	e.src.set(hpA, hpData(40))
	calls, reads := len(e.slack.calls()), e.src.readCount()
	e.pub.MarkRun(hpRun1)

	wakes := e.runWakes(time.Hour)
	if wakes > 13 {
		t.Errorf("%d wakes in an hour with no bot token", wakes)
	}
	if warns := warnLines(e.logs.String()); len(warns) != 0 {
		t.Errorf("%d warnings with no bot token: %v", len(warns), warns[0])
	}
	if len(e.slack.calls()) != calls || e.src.readCount() != reads {
		t.Errorf("the change was served with no token: %d calls, %d reads", len(e.slack.calls())-calls, e.src.readCount()-reads)
	}
	if e.pub.changes.size() != 0 {
		t.Error("a change job waits for a token that an open could not use either")
	}
}

// A change job that fails its Home read backs off like an open, and never spins.
func TestHomeChange_AHomeReadErrorBacksOff(t *testing.T) {
	e := viewerEnv(t)
	e.src.mu.Lock()
	e.src.err = errHPDB
	e.src.mu.Unlock()
	e.src.set(hpA, hpData(40))
	e.pub.MarkRun(hpRun1)
	wakes := e.runWakes(time.Minute)
	if wakes > 8 {
		t.Errorf("%d wakes in a minute for a failing read: no backoff", wakes)
	}
	e.src.mu.Lock()
	e.src.err = nil
	e.src.mu.Unlock()
	e.run(2 * time.Minute)
	if got := e.slack.populated("U1"); len(got) != 2 || got[1].fp != hpFP(hpData(40)) {
		t.Errorf("the change must publish once the read recovers: %+v", got)
	}
}
