package slacksvc

import (
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// PRD #4846 m3: what the writer's sync record must prove before a forced pass may skip its
// chat.update. The record names the (channel, root) it describes and the render Slack last
// acknowledged there; a record of another root, and a record of an empty fingerprint, are no proof.
// The tests drive one forced pass (RequestRefusalRefresh, then the promotion on the fake clock) and
// count what it sends.

// syncRecord is the writer's sync record of the run's root, if it has one.
func (r *refreshEnv) syncRecord() (rootRecord, bool) {
	w := r.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	rec, ok := w.roots[r.id]
	return rec, ok
}

// syncedOnA creates the card, then lets Slack acknowledge an edit of B and an edit of A on its root:
// the root's record is untainted and synced on A. It returns that root.
func (r *refreshEnv) syncedOnA() string {
	r.t.Helper()
	r.steady()
	root := r.root()
	for _, fp := range []string{"B", "A"} {
		r.setRender(fp)
		r.clk.advance(time.Second)
		r.n.markCard(r.id, PriorityStatus)
		r.serve(1)
	}
	want := rootRecord{channel: r.row().ChannelID, root: root, syncedFP: "A"}
	if rec, ok := r.syncRecord(); !ok || rec != want {
		r.t.Fatalf("setup: the record must be synced on A on the first root: have %+v (stored %v), want %+v", rec, ok, want)
	}
	if got := r.showing(root); got != "A" {
		r.t.Fatalf("setup: Slack must show A on the first root, shows %q", got)
	}
	return root
}

// forcedPass asks for one refusal redraw and serves it once it is due.
func (r *refreshEnv) forcedPass() {
	r.t.Helper()
	r.request()
	r.clk.advance(cardTelemetryFloor)
	r.serve(1)
}

// wantLastEdit requires that the newest chat.update went to (channel, ts).
func (r *refreshEnv) wantLastEdit(channel, ts string) {
	r.t.Helper()
	if len(r.fp.updateBlocks) == 0 {
		r.t.Fatal("no chat.update was made")
	}
	if last := r.fp.updateBlocks[len(r.fp.updateBlocks)-1]; last.channel != channel || last.ts != ts {
		r.t.Fatalf("the last chat.update went to %s/%s, want %s/%s", last.channel, last.ts, channel, ts)
	}
}

// A record of acknowledged render A on one root proves nothing about another root, whichever half of
// the root's identity differs. The first case is the one the owner can reach: the card's delivery is
// invalidated while the owner stays on the same DM, so the writer posts a replacement root there
// (same channel, new ts) with the render of that moment (B); the run then returns to A, so the
// stale record's fingerprint equals the render and only its root tells it apart. The forced pass
// must edit the new root, which shows B.
func TestCardRefreshASyncRecordOfAnotherRootIsNoProof(t *testing.T) {
	t.Run("root replaced within the same DM", func(t *testing.T) {
		r := newRefreshEnv(t, "O")
		oldRoot := r.syncedOnA()

		r.setRender("B")
		r.row().DeliveryInvalidatedAt = ts(r.clk.now())
		r.n.markCard(r.id, PriorityStatus)
		r.settle()
		newRoot := r.root()
		if newRoot == oldRoot || r.row().ChannelID != "D1" || r.row().DeliveryInvalidatedAt.Valid {
			t.Fatalf("setup: the root must be replaced within D1: %+v", r.row())
		}
		r.setShowing(newRoot, "B")
		r.setRender("A")

		base := r.counts()
		r.forcedPass()
		r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
		r.wantLastEdit("D1", newRoot)
		if got := r.showing(newRoot); got != "A" {
			t.Fatalf("Slack must show the render on the new root, shows %q", got)
		}
		if got := r.row().CardFingerprint.String; got != "A" {
			t.Fatalf("the store must record the render, has %q", got)
		}
	})

	// A ts is unique only within its channel, so the same ts in another DM is another message. No
	// replacement flow produces that pair here (the fake Slack numbers every message), so the anchor
	// is set to it directly: the owner is on D2 and the anchor names the old ts in D2.
	t.Run("same ts in another DM", func(t *testing.T) {
		r := newRefreshEnv(t, "O")
		root := r.syncedOnA()

		r.row().ChannelID = "D2"
		r.cl.slackID = "U2"

		base := r.counts()
		r.forcedPass()
		r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
		r.wantLastEdit("D2", root)
	})
}

// A render whose fingerprint is empty (it could not be hashed) is never proof, although an
// acknowledged edit of it leaves a clean record whose synced fingerprint is empty too: the forced
// pass edits instead of taking the no-edit shortcut.
func TestCardRefreshAnEmptyFingerprintIsNoProof(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.steady()
	root := r.root()

	r.setRender("")
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1) // an empty fingerprint never matches the stored one: the edit is made
	want := rootRecord{channel: r.row().ChannelID, root: root}
	if rec, ok := r.syncRecord(); !ok || rec != want {
		t.Fatalf("setup: the record must be clean with an empty synced fingerprint: have %+v (stored %v), want %+v", rec, ok, want)
	}

	base := r.counts()
	r.forcedPass()
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	r.wantLastEdit(r.row().ChannelID, root)
}

// A request for a run of an excluded kind that the writer has not seen yet is stored like any other.
// Its promotion marks it, and its pass reads the run's kind, excludes it and leaves nothing behind:
// no read, no chat.update, no forced entry; a later request for it is then ignored.
func TestCardRefreshARequestForAnUnseenExcludedKindIsStoredThenDropped(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.rc().Kind = runkind.Chat
	base := r.counts()

	r.request()
	if !r.refusalPending(r.id) {
		t.Fatal("a run the writer has not excluded yet must have its request stored")
	}
	r.serve(1)
	r.wantSince(base, counts{})
	if r.refusalPending(r.id) {
		t.Fatal("the promoted request must be consumed")
	}
	if entry, _ := r.forced(r.id); entry || len(r.marks()) != 0 {
		t.Fatalf("the excluded run must leave no entry: %v", r.marks())
	}

	r.request()
	if r.refusalPending(r.id) {
		t.Fatal("a request for a run the writer has excluded must be ignored")
	}
}
