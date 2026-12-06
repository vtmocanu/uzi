package slacksvc

import (
	"context"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// A run's terminal thread reply is posted with reply_broadcast so it also shows in the DM timeline
// (#5022); every other post of the run is an ordinary one.
func TestNotifierTerminalReplyIsBroadcast(t *testing.T) {
	for _, status := range []string{"completed", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			rc := baseRun(status)
			rc.MrIid = text8(7)
			fs := &fakeNotifStore{
				rc:       rc,
				delivery: txt("U123"),
				msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
			}
			fp := &fakePoster{dmChannel: "D1"}
			n := NewNotifier(fs, fp, fixedBase, nil)
			n.handle(context.Background(), stateEvent{runID: rc.ID, status: status})

			if len(fp.blocks) != 1 {
				t.Fatalf("want exactly one terminal reply, got %+v", fp.blocks)
			}
			got := fp.blocks[0]
			if got.thread != "ts1" || !got.broadcast {
				t.Fatalf("the terminal reply must be a broadcast under the root: %+v", got)
			}
		})
	}

	t.Run("a gate card is not broadcast", func(t *testing.T) {
		rc := baseRun("awaiting_approval")
		fs := &fakeNotifStore{
			rc:        rc,
			delivery:  txt("U1"),
			msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
			planCount: 1,
		}
		fp := &fakePoster{dmChannel: "D1"}
		n := NewNotifier(fs, fp, fixedBase, nil)
		n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
		if len(fp.blocks) != 1 || fp.blocks[0].broadcast {
			t.Fatalf("the gate card must post without broadcast: %+v", fp.blocks)
		}
	})

	t.Run("a milestone line is not broadcast", func(t *testing.T) {
		rc := milestoneRun(t, 3, 7, "m4")
		fs := &fakeNotifStore{
			rc:       rc,
			delivery: txt("U1"),
			msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
		}
		fp := &fakePoster{dmChannel: "D1"}
		n := NewNotifier(fs, fp, fixedBase, nil)
		n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
		if len(fp.posts) != 1 {
			t.Fatalf("want one milestone line, got %+v", fp.posts)
		}
		for _, b := range fp.blocks {
			if b.broadcast {
				t.Fatalf("a milestone post must not broadcast: %+v", b)
			}
		}
	})
}
