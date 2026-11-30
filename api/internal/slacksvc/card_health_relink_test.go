package slacksvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// threadPostsUnder counts the replies posted under a root.
func (e *writerCardEnv) threadPostsUnder(root string) int {
	n := 0
	for _, c := range e.fp.blocks {
		if c.thread == root {
			n++
		}
	}
	return n
}

// A health nudge whose root a relink invalidated is not lost: the card writer replaces the root and
// exactly one nudge is posted to the replacement thread.
func TestCardHealthNudgeSurvivesARelink(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.rc().Health = "stalled"
	e.cl.slackID = "U2" // relinked: the verified DM is no longer the anchor's
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
	if e.threadPostsUnder(e.row().RootTs) != 0 {
		t.Fatalf("nothing may be posted to the old DM: %+v", e.fp.blocks)
	}
	e.settle()
	if e.row().ChannelID != "D2" {
		t.Fatalf("the root must have been replaced on the new DM: %+v", e.row())
	}
	if got := e.threadPostsUnder(e.row().RootTs); got != 1 {
		t.Fatalf("want exactly one nudge in the replacement thread, got %d: %+v", got, e.fp.blocks)
	}
	e.settle()
	if got := e.threadPostsUnder(e.row().RootTs); got != 1 {
		t.Fatalf("the nudge must not repeat: %d", got)
	}
}

// The episode ended before the replacement root existed: the held nudge is not posted late.
func TestCardHealthNudgeIsDroppedWhenTheEpisodeEndedBeforeTheRelinkLands(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.rc().Health = "stalled"
	e.cl.slackID = "U2"
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
	e.rc().Health = ""
	e.settle()
	if got := e.threadPostsUnder(e.row().RootTs); got != 0 {
		t.Fatalf("a nudge for a cleared episode must not post: %d", got)
	}
}

// staleAnchorRead runs hook right after the first anchor read returns, so a test can let the card
// writer finish a replacement while the caller still holds the old anchor.
type staleAnchorRead struct {
	*cardLive
	hook func()
}

func (s *staleAnchorRead) GetSlackRunMessage(ctx context.Context, id uuid.UUID) (store.SlackRunMessage, error) {
	r, err := s.cardLive.GetSlackRunMessage(ctx, id)
	if h := s.hook; h != nil {
		s.hook = nil
		h()
	}
	return r, err
}

// The writer completes the replacement after the nudge's anchor read but before the nudge is held:
// the reconcile the replacement queued runs after the held nudge is stored, and drives the replay.
func TestCardHealthNudgeSurvivesAReplacementThatFinishesBeforeItIsHeld(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	st := &staleAnchorRead{cardLive: e.cl}
	e.n.store, e.n.cardStore = st, st
	e.n.verifier = NewDeliveryVerifier(st, e.fp, nil)
	e.rc().Health = "stalled"
	e.cl.slackID = "U2"
	st.hook = func() { e.n.markCard(e.id, PriorityStatus); e.writer() }
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
	e.settle()
	if e.row().ChannelID != "D2" {
		t.Fatalf("the replacement must have completed: %+v", e.row())
	}
	if got := e.threadPostsUnder(e.row().RootTs); got != 1 {
		t.Fatalf("want exactly one nudge in the replacement thread, got %d: %+v", got, e.fp.blocks)
	}
}

// The same health value recurring after a clear is a new episode: the held nudge is not posted for it.
func TestCardHealthNudgeIsBoundToItsEpisodeNotTheEnum(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.rc().Health = "stalled"
	e.rc().HealthSince = ts(time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC))
	e.cl.slackID = "U2"
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
	e.rc().HealthSince = ts(time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)) // cleared, then stalled again
	e.settle()
	if got := e.threadPostsUnder(e.row().RootTs); got != 0 {
		t.Fatalf("a nudge of an earlier episode must not post: %d", got)
	}
}

// approval_idle threads under the gate: the replay runs after the reconcile re-posted it.
func TestCardHealthNudgeApprovalIdleThreadsUnderTheRepostedGate(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	e.rc().Health = healthApprovalIdle
	e.cl.slackID = "U2"
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: healthApprovalIdle, reason: "idle", nudge: true})
	e.settle()
	row := e.row()
	if row.ChannelID != "D2" || !row.GateTs.Valid {
		t.Fatalf("the gate must be re-posted on the replacement: %+v", row)
	}
	if got := e.threadPostsUnder(row.GateTs.String); got != 1 {
		t.Fatalf("the nudge must thread under the re-posted gate, got %d: %+v", got, e.fp.blocks)
	}
}

// The drain queue is full when the replacement lands, so the reconcile is refused and only the card
// is re-marked: the held nudge must still be replayed once the queue drains, with no further run event.
func TestCardHealthNudgeSurvivesAFullReconcileQueue(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.rc().Health = "stalled"
	e.cl.slackID = "U2"
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
	for filled := false; !filled; {
		select {
		case e.n.ch <- stateEvent{runID: uuid.New(), status: "running"}:
		default:
			filled = true
		}
	}
	e.writer() // replaces the root; its reconcile is refused by the full queue
	for len(e.n.ch) > 0 {
		<-e.n.ch // the queue drains
	}
	e.clk.advance(cardQueueRetry + time.Second)
	e.settle()
	if e.row().ChannelID != "D2" {
		t.Fatalf("the replacement must have completed: %+v", e.row())
	}
	if got := e.threadPostsUnder(e.row().RootTs); got != 1 {
		t.Fatalf("want exactly one nudge once the queue drains, got %d: %+v", got, e.fp.blocks)
	}
}
