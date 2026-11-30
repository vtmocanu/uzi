package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 M2 rework: inbound authorization, gate-identity binding, the health-path decision
// re-post, the fenced-miss stop and the verifier's index bound. liveStore's ClearSlackRunGateIf
// binds a clear to the gate's ts AND generation (IS NOT DISTINCT FROM), as the query does.

// An invalidated anchor refuses a press even when the owner is still on the same DM and the
// card's ts and state are the live gate's (the replacement failed after the invalidation).
func TestApproveOnInvalidatedAnchorSameDMIsRefused(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	gateTs := e.ls.row.GateTs.String
	e.ls.row.DeliveryInvalidatedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}

	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	a := gateAction(ActionGateApprove, e.rc.ID)
	a.ChannelID, a.MessageTS = "D1", gateTs
	g.HandleBlockAction(context.Background(), a)

	if len(sub.approvals) != 0 || len(sub.submitted) != 0 {
		t.Fatalf("a press on an invalidated anchor must not approve: %+v", sub.approvals)
	}
	if len(e.fp.ephemerals) == 0 || !strings.Contains(e.fp.ephemerals[len(e.fp.ephemerals)-1].text, "superseded") {
		t.Fatalf("the press must be refused with the superseded notice: %+v", e.fp.ephemerals)
	}
	// Control: the same press on the live anchor approves.
	e.ls.row.DeliveryInvalidatedAt = pgtype.Timestamptz{}
	sub.cl = newFakeClaimer(*e.ls.row) // the approve goes through the shared claim flow (PRD #4847)
	g.HandleBlockAction(context.Background(), a)
	if len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimApprove {
		t.Fatalf("control: a live anchor must approve: %+v", sub.cl.submits)
	}
}

// rejectPendingReply arms a legacy reject-pending gate (seeded, as an older deploy left it) on a
// live run and returns the reply that carries its reason, with a replier over the same store.
func rejectPendingReply(t *testing.T, e *liveEnv, sub *fakeSubmitter) (*Replier, MessageReply) {
	t.Helper()
	e.withPlan()
	e.state("awaiting_approval")
	e.ls.row.GateState = txt(gateStateRejectPending)
	r := NewReplier(e.ls, sub, e.fp, nil)
	return r, MessageReply{SlackUserID: "U1", ChannelID: "D1", ThreadTS: e.ls.row.RootTs, MessageTS: "9999.1", Text: "not this plan"}
}

// The replier's settle is bound to the claim that resolved the gate: a newer card cannot be
// stamped while the claim is held (the production re-card is refused), and one stamped after the
// claim was restored survives the old claim's late settle and clear.
func TestReplierResolveClearIsBoundToTheResolvedGate(t *testing.T) {
	recard := func(e *liveEnv) {
		e.ls.rc.GateRevision, e.ls.planCount = 4, 2
		e.state("awaiting_approval")
	}

	t.Run("same gate settles", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_approval")
		sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
		r, reply := rejectPendingReply(t, e, sub)
		r.HandleMessage(context.Background(), reply)

		if len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimReject || sub.cl.settled != 1 {
			t.Fatalf("the reasoned reject must be claimed, submitted and settled: %+v settled %d", sub.cl.submits, sub.cl.settled)
		}
		if e.ls.row.GateTs.Valid || e.ls.row.GateDecidedRevision.Int64 != 3 {
			t.Fatalf("the resolved gate must be cleared with revision 3 decided: %+v", e.ls.row)
		}
	})

	t.Run("a re-card during submission is refused while the claim is held", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_approval")
		sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
		r, reply := rejectPendingReply(t, e, sub)
		e.n.SetGateClaimer(sub.cl)
		ts := e.ls.row.GateTs.String
		var duringTs, duringState string
		var duringPosts int
		sub.onSubmit = func() {
			m := e.mark()
			recard(e)
			duringPosts, duringTs, duringState = len(e.fp.blocks)-m.blocks, e.ls.row.GateTs.String, e.ls.row.GateState.String
		}
		r.HandleMessage(context.Background(), reply)

		if duringPosts != 0 || duringTs != ts || duringState != gateStateSubmitting {
			t.Fatalf("the re-card must post and stamp nothing while claimed: posts %d ts %q state %q", duringPosts, duringTs, duringState)
		}
		if len(sub.cl.submits) != 1 || e.ls.row.GateTs.Valid {
			t.Fatalf("the claim's verdict must land and settle the gate: %+v / %+v", sub.cl.submits, e.ls.row)
		}
		recard(e)
		if e.ls.row.GateRevision.Int64 != 4 || e.ls.row.GateState.String != gateStateOpen {
			t.Fatalf("control: the newer revision is carded once settled: %+v", e.ls.row)
		}
	})

	t.Run("a newer gate stamped after the claim was restored survives the old claim", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_approval")
		sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
		r, reply := rejectPendingReply(t, e, sub)
		e.n.SetGateClaimer(sub.cl)
		ts := e.ls.row.GateTs.String
		sub.cl.submitErr = notWritten(errors.New("transient"))
		r.HandleMessage(context.Background(), reply)
		if sub.cl.restored != 1 || e.ls.row.GateTs.String != ts || e.ls.row.GateState.String != gateStateRejectPending {
			t.Fatalf("the failed write must restore the legacy pending state: restored %d row %+v", sub.cl.restored, e.ls.row)
		}
		claimID := sub.cl.claims[0].ClaimID

		recard(e)
		newer := *e.ls.row
		if newer.GateTs.String == ts || newer.GateRevision.Int64 != 4 {
			t.Fatalf("the restored gate must be re-carded by the newer revision: %+v", newer)
		}
		// These exercise the fake claimer's claim-id fence; the real SQL fence is proven by the store
		// LiveDB test TestOldClaimCannotTouchANewerGateLiveDB.
		if _, wrote, _ := sub.cl.SettleGateClaim(context.Background(), e.rc.ID, claimID); wrote {
			t.Fatal("the old claim's settle wrote")
		}
		if _, wrote, _ := sub.cl.ClearGateClaim(context.Background(), e.rc.ID, claimID); wrote {
			t.Fatal("the old claim's clear wrote")
		}
		if *e.ls.row != newer || e.ls.row.GateDecidedRevision.Valid {
			t.Fatalf("the newer gate must be intact with nothing decided: %+v", e.ls.row)
		}
	})
}

// The replier's gate edit goes only to the anchor's own DM: an owner whose verified DM moved on
// gets neither the old card edited nor the new DM written, only the ephemeral. The verdict is
// still recorded.
func TestReplierGateEditNotSentWhenVerifiedDMIsNoLongerTheAnchors(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
	r, reply := rejectPendingReply(t, e, sub)
	m := e.mark()
	e.relink("U2")
	r.HandleMessage(context.Background(), reply)

	if len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimReject || sub.cl.settled != 1 {
		t.Fatalf("the reject must still be recorded: %+v settled %d", sub.cl.submits, sub.cl.settled)
	}
	if got := e.fp.updateBlocks[m.updates:]; len(got) != 0 {
		t.Fatalf("no gate edit may go to either DM: %+v", got)
	}
	if got := e.fp.blocks[m.blocks:]; len(got) != 0 {
		t.Fatalf("nothing may be posted to either DM: %+v", got)
	}
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; !strings.Contains(last.text, "Plan rejected") || last.channel != "D1" {
		t.Fatalf("the ephemeral fallback is missing: %+v", e.fp.ephemerals)
	}
}

// hookPoster runs onUpdate before an UpdateBlocks at a given ts, to model another writer acting
// while the notifier's edit is in flight.
type hookPoster struct {
	*fakePoster
	atTs     string
	onUpdate func()
}

func (h *hookPoster) UpdateBlocks(ctx context.Context, ch, ts, fallback string, blks []slack.Block) error {
	if ts == h.atTs && h.onUpdate != nil {
		h.onUpdate()
	}
	return h.fakePoster.UpdateBlocks(ctx, ch, ts, fallback, blks)
}

// markHookStore runs hooks around the pending-close mark, to model another writer acting between
// the notifier's decision to close and its edit.
type markHookStore struct {
	*cardLive
	before, after func()
}

func (m *markHookStore) SetSlackGateClosePendingIf(ctx context.Context, a store.SetSlackGateClosePendingIfParams) (store.SlackRunMessage, error) {
	if m.before != nil {
		m.before()
	}
	r, err := m.cardLive.SetSlackGateClosePendingIf(ctx, a)
	if err == nil && m.after != nil {
		m.after()
	}
	return r, err
}

// The notifier's close of a gate the run left (the live card path) is bound to that gate: it marks
// the close, edits that card and clears that gate; a newer card, a newer generation or a claim
// that wins in between stops the edit or the clear.
func TestNotifierGateCloseIsBoundToTheClosedGate(t *testing.T) {
	// newerCard and newerGeneration are what a production re-card writes: a fresh ts and generation
	// (or the same ts at a newer generation), the pending flag cleared.
	newerCard := func(e *writerCardEnv) {
		r := e.row()
		r.GateTs, r.GateGeneration, r.GateClosePending = txt("newer-gate"), pgtype.Int4{Int32: 2, Valid: true}, false
	}
	newerGeneration := func(e *writerCardEnv) {
		r := e.row()
		r.GateGeneration, r.GateClosePending = pgtype.Int4{Int32: 2, Valid: true}, false
	}
	type fx struct {
		e        *writerCardEnv
		ts       string
		gen      pgtype.Int4
		before   func()
		after    func()
		inFlight func()
	}
	run := func(t *testing.T, setup func(x *fx)) *fx {
		t.Helper()
		e := newWriterCardEnv(t, "awaiting_approval")
		e.withPlan()
		e.steady("awaiting_approval")
		x := &fx{e: e, ts: e.row().GateTs.String, gen: e.row().GateGeneration}
		if x.ts == "" || !x.gen.Valid {
			t.Fatalf("no gate was carded: %+v", e.row())
		}
		setup(x)
		hooks := &markHookStore{cardLive: e.cl, before: x.before, after: x.after}
		e.n = NewNotifier(hooks, e.fp, fixedBase, nil)
		e.n.cards.now = e.clk.now
		e.n.SetRunCardSource(e.src)
		e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
			if ts == x.ts && x.inFlight != nil {
				x.inFlight()
			}
			return nil
		}
		e.rc().Status = "running"
		e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
		return x
	}
	edited := func(x *fx) bool { _, ok := findUpdateBlock(x.e.fp.updateBlocks, x.ts); return ok }

	t.Run("the same gate is marked, edited and cleared, bound to its ts and generation", func(t *testing.T) {
		x := run(t, func(*fx) {})
		if !edited(x) || x.e.row().GateTs.Valid || x.e.row().GateClosePending {
			t.Fatalf("the close must edit the card and clear the gate and the flag: %+v", x.e.row())
		}
		if len(x.e.cl.pending) != 1 || x.e.cl.pending[0].ExpectedGateTs.String != x.ts || x.e.cl.pending[0].ExpectedGateGeneration != x.gen {
			t.Fatalf("the mark is not bound to the closed gate: %+v", x.e.cl.pending)
		}
		if len(x.e.cl.gateCleared) != 1 || x.e.cl.gateCleared[0].ExpectedGateTs.String != x.ts || x.e.cl.gateCleared[0].ExpectedGateGeneration != x.gen {
			t.Fatalf("the clear is not bound to the closed gate: %+v", x.e.cl.gateCleared)
		}
	})

	for name, adv := range map[string]func(e *writerCardEnv){"a newer card": newerCard, "a newer generation at the same ts": newerGeneration} {
		t.Run(name+" after the mark and before the edit: no edit and no clear", func(t *testing.T) {
			x := run(t, func(f *fx) { f.after = func() { adv(f.e) } })
			if edited(x) || len(x.e.cl.gateCleared) != 0 {
				t.Fatalf("a close for a gate that moved on must edit and clear nothing: edited=%v cleared=%+v", edited(x), x.e.cl.gateCleared)
			}
			if !x.e.row().GateTs.Valid || x.e.row().GateGeneration.Int32 != 2 {
				t.Fatalf("the newer gate must be intact: %+v", x.e.row())
			}
		})
		t.Run(name+" during the in-flight edit survives the clear", func(t *testing.T) {
			x := run(t, func(f *fx) { f.inFlight = func() { adv(f.e) } })
			if len(x.e.cl.gateCleared) != 1 || x.e.cl.gateCleared[0].ExpectedGateTs.String != x.ts || x.e.cl.gateCleared[0].ExpectedGateGeneration != x.gen {
				t.Fatalf("the clear must still be bound to the closed gate: %+v", x.e.cl.gateCleared)
			}
			if !x.e.row().GateTs.Valid || x.e.row().GateGeneration.Int32 != 2 {
				t.Fatalf("the newer gate was wiped by the old gate's clear: %+v", x.e.row())
			}
		})
	}

	t.Run("a claim that wins before the mark stops the close", func(t *testing.T) {
		var cl *fakeClaimer
		x := run(t, func(f *fx) {
			cl = newLiveClaimer(f.e.cl.liveStore)
			f.before = func() {
				r := f.e.row()
				if _, won, err := cl.ClaimGate(context.Background(), GateClaimRequest{
					RunID: f.e.id, GateTS: r.GateTs.String, GateRevision: 3, ChannelID: r.ChannelID, RootTS: r.RootTs,
					Kind: GateClaimApprove, Allowed: []string{gateStateOpen}, ClaimID: uuid.New(),
				}); err != nil || !won {
					t.Errorf("the claim must win on the unmarked gate: won=%v err=%v", won, err)
				}
			}
		})
		if edited(x) || len(x.e.cl.gateCleared) != 0 || x.e.row().GateClosePending {
			t.Fatalf("a claimed gate must be neither marked, edited nor cleared: %+v", x.e.row())
		}
		if x.e.row().GateState.String != gateStateSubmitting || !x.e.row().GateClaimID.Valid {
			t.Fatalf("the claim must keep the anchor: %+v", x.e.row())
		}
	})

	t.Run("a claim attempted after the mark is refused", func(t *testing.T) {
		var won bool
		x := run(t, func(f *fx) {
			cl := newLiveClaimer(f.e.cl.liveStore)
			f.after = func() {
				var err error
				_, won, err = cl.ClaimGate(context.Background(), GateClaimRequest{
					RunID: f.e.id, GateTS: f.ts, GateRevision: 3, ChannelID: f.e.row().ChannelID, RootTS: f.e.row().RootTs,
					Kind: GateClaimApprove, Allowed: []string{gateStateOpen}, ClaimID: uuid.New(),
				})
				if err != nil {
					t.Errorf("claim: %v", err)
				}
			}
		})
		if won || x.e.row().GateClaimID.Valid || !edited(x) || x.e.row().GateTs.Valid {
			t.Fatalf("a close and a claim exclude each other: won=%v row=%+v", won, x.e.row())
		}
	})
}

// After a health-path replacement the pending decision is re-posted into the new thread along
// with the nudge.
func TestHealthRelinkRepostsGateAndQuestionWithTheNudge(t *testing.T) {
	t.Run("awaiting_approval", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_approval")
		e.withPlan()
		e.state("awaiting_approval")
		m := e.mark()
		e.relink("U2")
		e.health(healthApprovalIdle, true)

		e.assertOnlyDM(m, "D2")
		row := e.assertMovedTo("D2")
		after := e.fp.blocks[m.blocks:]
		var plan, gate, nudge bool
		for _, c := range after {
			if c.thread != row.RootTs && c.thread != row.GateTs.String {
				continue
			}
			switch {
			case c.fallback == "Plan ready for review":
				plan = true
			case c.fallback == "Plan ready for review in uzi":
				gate = c.thread == row.RootTs
			case c.channel == "D2" && c.thread == row.GateTs.String && c.fallback != "":
				nudge = true
			}
		}
		if !row.GateTs.Valid || !plan || !gate || !nudge {
			t.Fatalf("plan=%v gate=%v nudge=%v under the new thread: row=%+v calls=%+v", plan, gate, nudge, row, after)
		}
	})
	t.Run("awaiting_input", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_input")
		e.ls.question = questionJSON(t, "q-1", runquestion.Item{Header: "Store", Question: "Which store?"})
		e.state("awaiting_input")
		m := e.mark()
		e.relink("U2")
		e.health("stalled", true)

		e.assertOnlyDM(m, "D2")
		row := e.assertMovedTo("D2")
		var question, nudge bool
		for _, c := range e.fp.blocks[m.blocks:] {
			if c.channel != "D2" || c.thread != row.RootTs {
				continue
			}
			if c.fallback == "The run needs your answer" {
				question = true
			} else if c.fallback != "" {
				nudge = true
			}
		}
		if !question || !nudge || row.QuestionID.String != "q-1" {
			t.Fatalf("question=%v nudge=%v row=%+v calls=%+v", question, nudge, row, e.fp.blocks[m.blocks:])
		}
	})
}

// A fenced write that matches no row means the anchor moved: the event stops there and posts
// nothing more into the thread.
func TestFencedMissEndsTheEvent(t *testing.T) {
	e := newLiveEnv(t, "awaiting_input")
	e.ls.question = questionJSON(t, "q-1", runquestion.Item{Header: "Store", Question: "Which store?"})
	e.state("awaiting_input")
	e.ls.rc.MilestonesFrozen = mjson(t, []map[string]string{{"id": "m1", "title": "One"}, {"id": "m2", "title": "Two"}})
	e.ls.rc.MilestonesCompleted = mjson(t, []string{"m1"})
	e.ls.question = questionJSON(t, "q-2", runquestion.Item{Header: "Store", Question: "Which store now?"})
	e.ls.forceMiss = "SetSlackRunMilestoneNotified"
	m := e.mark()
	e.state("awaiting_input")

	if len(e.ls.milestoneSet) == 0 {
		t.Fatal("the milestone record was never attempted")
	}
	for _, c := range e.fp.blocks[m.blocks:] {
		if c.fallback == "The run needs your answer" {
			t.Fatalf("the question was posted after the fenced miss: %+v", c)
		}
	}
	// Control: with the fence back, the next event posts it.
	e.ls.forceMiss = ""
	e.state("awaiting_input")
	var posted bool
	for _, c := range e.fp.blocks[m.blocks:] {
		posted = posted || c.fallback == "The run needs your answer"
	}
	if !posted {
		t.Fatalf("control: the question must post once the write lands: %+v", e.fp.blocks[m.blocks:])
	}
}

func (e *liveEnv) setMilestonesDone(t *testing.T, done int) {
	t.Helper()
	e.ls.rc.MilestonesFrozen = mjson(t, []map[string]string{{"id": "m1", "title": "One"}, {"id": "m2", "title": "Two"}})
	ids := []string{"m1", "m2"}[:done]
	e.ls.rc.MilestonesCompleted = mjson(t, ids)
}

func (e *liveEnv) milestonePosts(from int) int {
	n := 0
	for _, p := range e.fp.posts[from:] {
		if strings.Contains(p.text, "🧩") {
			n++
		}
	}
	return n
}

// The limit-pause marker writes are fenced: a miss ends the event before the milestone line, and a
// later event (the control) posts it once the write lands.
func TestFencedLimitPauseMissEndsTheEvent(t *testing.T) {
	cases := []struct {
		name, miss string
		arrange    func(e *liveEnv) // runs after the anchor exists; leaves the event to fire
		fire       string
	}{
		{"record on a park", "SetSlackRunLimitPause", func(e *liveEnv) { e.setMilestonesDone(t, 1) }, "paused"},
		{"clear on resume", "ClearSlackRunLimitPause", func(e *liveEnv) {
			e.state("paused")
			e.setMilestonesDone(t, 1)
		}, "running"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLiveEnv(t, "running")
			e.state("running")
			tc.arrange(e)
			e.ls.forceMiss = tc.miss
			m := e.mark()
			e.state(tc.fire)
			if got := e.milestonePosts(m.posts); got != 0 {
				t.Fatalf("%d milestone line(s) posted after the fenced %s miss", got, tc.miss)
			}
			e.ls.forceMiss = ""
			e.state(tc.fire)
			if got := e.milestonePosts(m.posts); got != 1 {
				t.Fatalf("control: want the milestone line once the write lands, got %d: %+v", got, e.fp.posts[m.posts:])
			}
		})
	}
}

// Leaving a park into a decision clears the marker silently; a fenced miss there ends the event
// before the question posts.
func TestFencedSilentClearMissEndsTheEvent(t *testing.T) {
	e := newLiveEnv(t, "running")
	e.state("running")
	e.state("paused")
	e.ls.question = questionJSON(t, "q-1", runquestion.Item{Header: "Store", Question: "Which store?"})
	e.ls.forceMiss = "ClearSlackRunLimitPause"
	m := e.mark()
	e.state("awaiting_input")
	for _, c := range e.fp.blocks[m.blocks:] {
		if c.fallback == "The run needs your answer" {
			t.Fatalf("the question was posted after the fenced clear miss: %+v", c)
		}
	}
	e.ls.forceMiss = ""
	e.state("awaiting_input")
	var posted bool
	for _, c := range e.fp.blocks[m.blocks:] {
		posted = posted || c.fallback == "The run needs your answer"
	}
	if !posted {
		t.Fatalf("control: the question must post once the write lands: %+v", e.fp.blocks[m.blocks:])
	}
}

// On the health path the decision re-post after a replacement ends the event on a fenced miss:
// no nudge follows. (On a state event the question and gate writes are the last step, so a stop
// and a continue there are indistinguishable; the health nudge is what follows them.)
func TestHealthRedriveFencedMissSkipsTheNudge(t *testing.T) {
	for _, tc := range []struct{ name, status, miss string }{
		{"question record", "awaiting_input", "SetSlackRunQuestion"},
		{"gate record", "awaiting_approval", "SetSlackRunGateGenUnclaimed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, miss := range []bool{true, false} {
				e := newLiveEnv(t, tc.status)
				e.ls.question = questionJSON(t, "q-1", runquestion.Item{Header: "Store", Question: "Which store?"})
				e.withPlan()
				e.state(tc.status)
				e.relink("U2")
				if miss {
					e.ls.forceMiss = tc.miss
				}
				m := e.mark()
				e.health("stalled", true)
				var nudge bool
				for _, c := range e.fp.blocks[m.blocks:] {
					if c.channel == "D2" && c.thread != "" && c.fallback != "" && c.fallback != "The run needs your answer" &&
						!strings.HasPrefix(c.fallback, "Plan ready for review") {
						nudge = true
					}
				}
				if nudge == miss {
					t.Fatalf("miss=%v: nudge posted = %v: %+v", miss, nudge, e.fp.blocks[m.blocks:])
				}
			}
		})
	}
}

// A relink noticed only by the nudge's own send (the owner moved after the root edit verified)
// moves the anchor there; the pending gate is then re-posted into the new root before the nudge.
func TestHealthNudgeMovedAnchorRepostsTheGate(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	hp := &hookPoster{fakePoster: e.fp, atTs: e.ls.row.RootTs, onUpdate: func() { e.relink("U2") }}
	e.n = NewNotifier(e.ls, hp, fixedBase, nil)
	m := e.mark()
	e.health("stalled", true)

	row := e.assertMovedTo("D2")
	var gate, nudge bool
	for _, c := range e.fp.blocks[m.blocks:] {
		if c.channel != "D2" || c.thread != row.RootTs {
			continue
		}
		if c.fallback == "Plan ready for review in uzi" {
			gate = true
		} else if c.fallback != "" && !strings.HasPrefix(c.fallback, "Plan ready for review") {
			nudge = true
		}
	}
	if !gate || !nudge || !row.GateTs.Valid {
		t.Fatalf("gate=%v nudge=%v under the new root: row=%+v calls=%+v", gate, nudge, row, e.fp.blocks[m.blocks:])
	}
}

// A fenced miss in the nudge-path re-drive ends the event: no nudge reaches the new root.
func TestHealthNudgeMovedAnchorFencedMissSkipsTheNudge(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	hp := &hookPoster{fakePoster: e.fp, atTs: e.ls.row.RootTs, onUpdate: func() { e.relink("U2") }}
	e.n = NewNotifier(e.ls, hp, fixedBase, nil)
	e.ls.forceMiss = "SetSlackRunGateGenUnclaimed"
	m := e.mark()
	e.health("stalled", true)

	row := e.assertMovedTo("D2")
	for _, c := range e.fp.blocks[m.blocks:] {
		if c.channel == "D2" && c.thread == row.RootTs && c.fallback != "" && !strings.HasPrefix(c.fallback, "Plan ready for review") {
			t.Fatalf("nudge posted after a fenced gate miss in the re-drive: %+v", c)
		}
	}
}

// Failing OpenDM calls record nothing in the owner index.
func TestVerifiedDMFailuresDoNotGrowTheOwnerIndex(t *testing.T) {
	st := &countingDeliveryStore{text: txt("U1")}
	v := NewDeliveryVerifier(st, &fakePoster{openErr: fmt.Errorf("slack down")}, nil)
	for i := 0; i < 3000; i++ {
		v.VerifiedDM(context.Background(), uuid.New())
	}
	v.mu.Lock()
	owners := len(v.owner)
	v.mu.Unlock()
	if owners > deliveryCacheMax {
		t.Fatalf("owner index = %d after failing OpenDM, want <= %d", owners, deliveryCacheMax)
	}
}
