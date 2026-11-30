package slacksvc

import (
	"context"
	"testing"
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
