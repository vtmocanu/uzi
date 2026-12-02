package slacksvc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Repair pass on PRD #4845: the verified-DM seam on first roots and replacements, the notice fence
// order, the writer's handoff to the drain, telemetry on a final card and the link-confirm paging.

func invalidBlocksThenRelink(e *writerCardEnv, to string) func(thread string, blks []slack.Block) error {
	return func(thread string, blks []slack.Block) error {
		if thread == "" && hasPlanBlock(blks) {
			e.cl.slackID = to // the owner relinks while the first request is in flight
			return slack.SlackErrorResponse{Err: "invalid_blocks"}
		}
		return nil
	}
}

// The plan-list retry of a first root is its own verified send: an owner who relinked during the
// rejected request gets nothing from it, and nothing reaches the old DM.
func TestCardFirstRootInvalidBlocksRetryIsVerifiedAgain(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.fp.postErr = invalidBlocksThenRelink(e, "U2")
	e.publish("running")
	e.writer()
	if len(e.fp.posted) != 1 || len(e.fp.blocks) != 0 {
		t.Fatalf("only the rejected attempt may be made, nothing delivered: attempts=%d delivered=%+v", len(e.fp.posted), e.fp.blocks)
	}
	if e.row() != nil {
		t.Fatalf("no anchor may be recorded for a post that was not delivered: %+v", e.row())
	}
}

func TestCardReplacementInvalidBlocksRetryIsVerifiedAgain(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.cl.slackID = "U2" // the owner relinked: the anchor is replaced in D2
	e.fp.postErr = invalidBlocksThenRelink(e, "U3")
	delivered := len(e.fp.blocks)
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	for _, c := range e.fp.blocks[delivered:] {
		t.Fatalf("the retry must not post once the owner moved on: %+v", c)
	}
}

// A first root goes only to the DM the writer verified: an owner who relinked between that
// verification and the post is a mismatch, not a recipient.
func TestCardFirstRootToAChangedRecipientIsNotPosted(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.src.onRead = func() { e.cl.slackID = "U2" } // after the writer's VerifiedDM, before the post
	e.publish("running")
	e.writer()
	if len(e.fp.blocks) != 0 || len(e.fp.posted) != 0 {
		t.Fatalf("a changed recipient must get no post: %+v", e.fp.blocks)
	}
	e.src.onRead = nil
	e.clk.advance(time.Minute)
	e.n.markCard(e.id, PriorityStatus)
	e.settle()
	if e.rootPosts() != 1 || e.row() == nil || e.row().ChannelID != "D2" {
		t.Fatalf("the next pass must post once to the new DM: posts=%d row=%+v", e.rootPosts(), e.row())
	}
}

func TestCardReplacementToAChangedRecipientIsNotPosted(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.cl.slackID = "U2"
	e.src.onRead = func() { e.cl.slackID = "U3" }
	delivered := len(e.fp.blocks)
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if len(e.fp.blocks) != delivered || len(e.fp.posted) != delivered {
		t.Fatalf("a replacement must not go to a DM the writer did not verify: %+v", e.fp.blocks[delivered:])
	}
}

// The drain reaches a run before the writer has made its root and drops the state event; the
// reconcile the writer hands over after creating the root is what posts the open question.
func TestCardQuestionIsPostedOnceThroughTheReconcileHandoff(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_input")
	e.rc().LatestQuestionID = "q-1"
	e.cl.question = questionJSON(t, "q-1", questionItem())
	e.publish("awaiting_input")
	e.drain() // no anchor yet: the state event is dropped
	if len(e.fp.blocks) != 0 {
		t.Fatalf("nothing may be posted before the root exists: %+v", e.fp.blocks)
	}
	e.settle()
	if e.row() == nil || e.rootPosts() != 1 {
		t.Fatalf("the card must exist: row=%+v posts=%d", e.row(), e.rootPosts())
	}
	asks := 0
	for _, c := range e.fp.blocks {
		if c.thread == e.row().RootTs && strings.Contains(c.sectionText+c.fallback, "Which store?") {
			asks++
		}
	}
	if asks != 1 {
		t.Fatalf("the question must be posted exactly once under the card: %d, %+v", asks, e.fp.blocks)
	}
}

// ToDM compares the Slack id as well as the channel: a relink to another Slack user that resolves
// to the same DM channel is still a different recipient.
func TestCardFirstRootAndReplacementRefuseARelinkToTheSameChannel(t *testing.T) {
	t.Run("first root", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.fp.dmFor["U2"] = "D1" // same channel, different Slack id
		e.src.onRead = func() { e.cl.slackID = "U2" }
		e.publish("running")
		e.writer()
		if len(e.fp.blocks) != 0 || len(e.fp.posted) != 0 || e.row() != nil {
			t.Fatalf("a changed Slack id must get no first root: %+v", e.fp.blocks)
		}
	})
	t.Run("replacement", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.fp.dmFor["U3"] = "D2" // same channel as U2, different Slack id
		e.steady("running")
		e.cl.slackID = "U2" // relinked: the anchor is replaced, in D2
		e.src.onRead = func() { e.cl.slackID = "U3" }
		delivered := len(e.fp.blocks)
		e.n.markCard(e.id, PriorityStatus)
		e.writer()
		if len(e.fp.blocks) != delivered || len(e.fp.posted) != delivered {
			t.Fatalf("a replacement must not go to a Slack id the writer did not verify: %+v", e.fp.blocks[delivered:])
		}
	})
}

// handleNotify runs its fences after the final DM resolve, which can itself open a DM: authority
// revoked during that round trip stops the post and leaves a durable row pending.
type openHookPoster struct {
	*fakePoster
	onOpen func(call int)
	calls  int
}

func (p *openHookPoster) OpenDM(ctx context.Context, id string) (string, error) {
	p.calls++
	p.onOpen(p.calls)
	return p.fakePoster.OpenDM(ctx, id)
}

func TestHandleNotifyFenceRunsAfterTheFinalDMResolve(t *testing.T) {
	user, secret := uuid.New(), uuid.New()
	fence := &notifysvc.CredentialFence{SecretID: secret, Kind: store.KindAnthropicToken, EnablementRev: 3}
	enabled := store.GetSecretEnablementRow{ID: secret, Kind: store.KindAnthropicToken, EnablementRev: 3}
	fs := &fakeNotifStore{delivery: linked("U123"), secret: &enabled}
	fp := &openHookPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U123": "D1", "U456": "D2"}}}
	fp.onOpen = func(call int) {
		switch call {
		case 1:
			fs.delivery = linked("U456") // relinked during the first resolve: the final one opens another DM
		case 2:
			fs.secret = nil // revoked during that second open
		}
	}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleNotify(context.Background(), notifyEvent{userID: user, title: "t", credential: fence, deliveryID: uuid.New()})
	if fp.calls != 2 {
		t.Fatalf("the scenario needs the final resolve to open a DM: %d opens", fp.calls)
	}
	if len(fp.blocks) != 0 {
		t.Fatalf("a credential revoked during the final resolve must stop the post: %+v", fp.blocks)
	}
	if len(fs.marked) != 0 {
		t.Fatalf("the notification must stay pending, not settled: %v", fs.marked)
	}
}

// The writer's handoff event and the run's own state event can both reach the drain with the root
// in place: the terminal reply is posted once, whichever order the root and the event arrive in.
func TestCardTerminalReplyPostsOnceWhenWriterAndDrainBothSeeTheEvent(t *testing.T) {
	threadPosts := func(e *writerCardEnv) int {
		n := 0
		for _, c := range e.fp.blocks {
			if c.thread != "" {
				n++
			}
		}
		return n
	}
	t.Run("root before the event is drained", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.rc().Status = "completed"
		e.n.PublishState(e.id, "completed") // the event is queued and the run marked
		e.writer()                          // the writer creates the card first
		e.drain()
		e.settle()
		if got := threadPosts(e); got != 1 {
			t.Fatalf("the terminal reply must be posted exactly once, got %d: %+v", got, e.fp.blocks)
		}
	})
	t.Run("event drained before the root", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.rc().Status = "completed"
		e.n.PublishState(e.id, "completed")
		e.drain() // no anchor yet: the drain hands the run to the writer
		e.settle()
		// The drain found no anchor, so that reply is the accepted dropped-reply edge (PRD #4845
		// O6): the writer's handoff is a reconcile and never replays it. Never twice.
		if got := threadPosts(e); got > 1 {
			t.Fatalf("the terminal reply must never be posted twice, got %d: %+v", got, e.fp.blocks)
		}
	})
}

// A telemetry mark on a finalized card costs no Slack call, even with a cold DM cache.
func TestCardTelemetryOnAFinalCardOpensNoDM(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.publish("completed")
	e.settle()
	if !e.final() {
		t.Fatal("setup: the card must be final")
	}
	e.n.verifier = NewDeliveryVerifier(e.cl, e.fp, nil) // a restart: nothing cached
	opens, edits, reads := e.fp.openCalls, e.edits(), e.src.reads()
	e.telemetry()
	e.writer()
	if e.fp.openCalls != opens || e.edits() != edits || e.src.reads() != reads {
		t.Fatalf("telemetry on a final card must make no call: opens %d->%d edits %d->%d reads %d->%d",
			opens, e.fp.openCalls, edits, e.edits(), reads, e.src.reads())
	}
}

// A user with more runs than one page has every run marked on link confirm.
func TestCardLinkConfirmMarksEveryRunAcrossPages(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.user = store.User{ID: e.rc().UserID}
	e.cl.slackID = "U1"
	e.cl.userRuns = nil
	for i := 0; i < 450; i++ {
		e.cl.userRuns = append(e.cl.userRuns, uuid.New())
	}
	e.n.OnLinkConfirmed("U1")
	marks := e.marks()
	for _, id := range e.cl.userRuns {
		if _, ok := marks[id]; !ok {
			t.Fatalf("run %s was not marked: %d of %d marked", id, len(marks), len(e.cl.userRuns))
		}
	}
}
