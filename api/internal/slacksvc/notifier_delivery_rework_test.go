package slacksvc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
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

// rejectPendingReply arms a reject-pending gate on a live run and returns the reply that
// carries its reason, with a replier over the same store.
func rejectPendingReply(t *testing.T, e *liveEnv, sub *fakeSubmitter) (*Replier, MessageReply) {
	t.Helper()
	e.withPlan()
	e.state("awaiting_approval")
	e.ls.row.GateState = txt(gateStateRejectPending)
	r := NewReplier(e.ls, sub, e.fp, nil)
	return r, MessageReply{SlackUserID: "U1", ChannelID: "D1", ThreadTS: e.ls.row.RootTs, MessageTS: "9999.1", Text: "not this plan"}
}

// The replier's resolve-clear is bound to the gate the reply resolved: it clears that gate, and a
// newer card (other ts, or the same ts at a newer generation) stamped meanwhile survives.
func TestReplierResolveClearIsBoundToTheResolvedGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newerTs   string // "" = the same ts
		wantClear bool
	}{
		{"same gate clears", "", true},
		{"newer card at another ts survives", "newer-gate", false},
		{"newer generation at the same ts survives", "same", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLiveEnv(t, "awaiting_approval")
			sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
			r, reply := rejectPendingReply(t, e, sub)
			ts := e.ls.row.GateTs.String
			if tc.newerTs != "" {
				sub.onSubmit = func() {
					if tc.newerTs == "same" {
						e.ls.row.GateGeneration = pgtype.Int4{Int32: 2, Valid: true}
						return
					}
					e.ls.row.GateTs = txt(tc.newerTs)
					e.ls.row.GateGeneration = pgtype.Int4{Int32: 2, Valid: true}
				}
			}
			r.HandleMessage(context.Background(), reply)

			if len(sub.submitted) != 1 || sub.submitted[0].kind != "reject_plan" {
				t.Fatalf("the reasoned reject must be submitted: %+v", sub.submitted)
			}
			if len(e.ls.gateCleared) != 1 || e.ls.gateCleared[0].ExpectedGateTs.String != ts || e.ls.gateCleared[0].ExpectedGateGeneration.Int32 != 1 {
				t.Fatalf("clear not bound to the resolved gate and generation: %+v", e.ls.gateCleared)
			}
			if cleared := !e.ls.row.GateTs.Valid; cleared != tc.wantClear {
				t.Fatalf("gate cleared = %v, want %v: %+v", cleared, tc.wantClear, e.ls.row)
			}
		})
	}
}

// The replier's gate edit goes only to the anchor's own DM: an owner whose verified DM moved on
// gets neither the old card edited nor the new DM written, only the ephemeral.
func TestReplierGateEditNotSentWhenVerifiedDMIsNoLongerTheAnchors(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	r, reply := rejectPendingReply(t, e, sub)
	edits := len(e.fp.updateBlocks)
	e.relink("U2")
	r.HandleMessage(context.Background(), reply)

	if len(sub.submitted) != 1 {
		t.Fatalf("the reject must still be recorded: %+v", sub.submitted)
	}
	if got := e.fp.updateBlocks[edits:]; len(got) != 0 {
		t.Fatalf("no gate edit may go to either DM: %+v", got)
	}
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; !strings.Contains(last.text, "Plan rejected") {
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

// The notifier's close of a gate the run left is bound to that gate: it clears it, and a newer
// card stamped while the close edit was in flight survives.
func TestNotifierGateCloseIsBoundToTheClosedGate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		newer bool
		mut   func(e *liveEnv)
	}{
		{"same gate clears", false, nil},
		{"newer card at another ts survives", true, func(e *liveEnv) {
			e.ls.row.GateTs = txt("newer-gate")
			e.ls.row.GateGeneration = pgtype.Int4{Int32: 2, Valid: true}
		}},
		{"same ts, newer generation survives", true, func(e *liveEnv) {
			e.ls.row.GateGeneration = pgtype.Int4{Int32: 2, Valid: true}
		}},
	} {
		newer := tc.newer
		t.Run(tc.name, func(t *testing.T) {
			e := newLiveEnv(t, "awaiting_approval")
			e.withPlan()
			e.state("awaiting_approval")
			ts := e.ls.row.GateTs.String
			hp := &hookPoster{fakePoster: e.fp, atTs: ts}
			if tc.mut != nil {
				hp.onUpdate = func() { tc.mut(e) }
			}
			e.n = NewNotifier(e.ls, hp, fixedBase, nil)
			e.state("running")

			if len(e.ls.gateCleared) != 1 || e.ls.gateCleared[0].ExpectedGateTs.String != ts || e.ls.gateCleared[0].ExpectedGateGeneration.Int32 != 1 {
				t.Fatalf("clear not bound to the closed gate and generation: %+v", e.ls.gateCleared)
			}
			if cleared := !e.ls.row.GateTs.Valid; cleared == newer {
				t.Fatalf("gate cleared = %v with newer=%v: %+v", cleared, newer, e.ls.row)
			}
		})
	}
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
