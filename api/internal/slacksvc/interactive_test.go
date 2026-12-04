package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// ---- fakes --------------------------------------------------------------------

type ackRec struct {
	envelope string
	payload  []interface{}
}

// fakeAcker records every ACK, in order, optionally into a shared event log.
type fakeAcker struct {
	mu   sync.Mutex
	acks []ackRec
	log  *eventLog
}

func (f *fakeAcker) Ack(req socketmode.Request, payload ...interface{}) error {
	f.mu.Lock()
	f.acks = append(f.acks, ackRec{envelope: req.EnvelopeID, payload: payload})
	f.mu.Unlock()
	if f.log != nil {
		f.log.add("ack:" + req.EnvelopeID)
	}
	return nil
}

func (f *fakeAcker) snapshot() []ackRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ackRec(nil), f.acks...)
}

func (f *fakeAcker) count(envelope string) int {
	n := 0
	for _, a := range f.snapshot() {
		if a.envelope == envelope {
			n++
		}
	}
	return n
}

type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (l *eventLog) add(s string) { l.mu.Lock(); l.ev = append(l.ev, s); l.mu.Unlock() }
func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}

// fakeClock is a manually advanced interactiveClock: timers and request deadlines
// fire only on Advance, so no test waits on a wall-clock 2.5 s.
type fakeClock struct {
	mu        sync.Mutex
	t         time.Time
	timers    []*fakeTimer
	deadlines []*fakeDeadline
}

type fakeTimer struct {
	at             time.Time
	f              func()
	stopped, fired bool
}
type fakeDeadline struct {
	at     time.Time
	cancel context.CancelFunc
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) clock() interactiveClock {
	return interactiveClock{
		now: func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t },
		afterFunc: func(d time.Duration, f func()) func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			tm := &fakeTimer{at: c.t.Add(d), f: f}
			c.timers = append(c.timers, tm)
			return func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				was := !tm.stopped && !tm.fired
				tm.stopped = true
				return was
			}
		},
		withDeadline: func(parent context.Context, at time.Time) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(parent)
			c.mu.Lock()
			defer c.mu.Unlock()
			if !at.After(c.t) {
				cancel()
			} else {
				c.deadlines = append(c.deadlines, &fakeDeadline{at: at, cancel: cancel})
			}
			return ctx, cancel
		},
	}
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	var due []*fakeTimer
	for _, tm := range c.timers {
		if !tm.stopped && !tm.fired && !tm.at.After(c.t) {
			tm.fired = true
			due = append(due, tm)
		}
	}
	for _, dl := range c.deadlines {
		if !dl.at.After(c.t) {
			dl.cancel()
		}
	}
	c.mu.Unlock()
	for _, tm := range due {
		tm.f()
	}
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

type funcInbound func(ctx context.Context, a BlockAction)

func (f funcInbound) HandleBlockAction(ctx context.Context, a BlockAction) { f(ctx, a) }

type funcViews func(ctx context.Context, v ViewSubmission) ViewResponse

func (f funcViews) HandleViewSubmission(ctx context.Context, v ViewSubmission) ViewResponse {
	return f(ctx, v)
}

type ephRecorder struct {
	mu    sync.Mutex
	calls []ephemeralCall
}

func (e *ephRecorder) PostEphemeral(_ context.Context, ch, user, text string) error {
	e.mu.Lock()
	e.calls = append(e.calls, ephemeralCall{channel: ch, user: user, text: text})
	e.mu.Unlock()
	return nil
}
func (e *ephRecorder) snapshot() []ephemeralCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]ephemeralCall(nil), e.calls...)
}

type openerFunc func(ctx context.Context, trigger string, view slack.ModalViewRequest) error

func (f openerFunc) OpenView(ctx context.Context, trigger string, view slack.ModalViewRequest) error {
	return f(ctx, trigger, view)
}

// ---- builders -----------------------------------------------------------------

func req(envelope string) socketmode.Request {
	return socketmode.Request{Type: "interactive", EnvelopeID: envelope}
}

// pressCB is a block_actions callback from user pressing the given action ids in
// channel D1, carrying trigger id "trig".
func pressCB(user string, ids ...string) slack.InteractionCallback {
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions, User: slack.User{ID: user}, TriggerID: "trig"}
	cb.Container.ChannelID = "D1"
	cb.Container.MessageTs = "ts1"
	for _, id := range ids {
		cb.ActionCallback.BlockActions = append(cb.ActionCallback.BlockActions, &slack.BlockAction{ActionID: id})
	}
	return cb
}

func pressValueCB(user, id, value string) slack.InteractionCallback {
	cb := pressCB(user, id)
	cb.ActionCallback.BlockActions[0].Value = value
	return cb
}

func submitCB(user, callbackID string, blockIDs ...string) slack.InteractionCallback {
	vals := map[string]map[string]slack.BlockAction{}
	for _, b := range blockIDs {
		vals[b] = map[string]slack.BlockAction{"a": {Value: "v"}}
	}
	return slack.InteractionCallback{
		Type: slack.InteractionTypeViewSubmission,
		User: slack.User{ID: user},
		View: slack.View{ID: "V1", Hash: "h1", CallbackID: callbackID, PrivateMetadata: "meta", State: &slack.ViewState{Values: vals}},
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func lanesIdle(d *interactiveDeps) bool {
	d.lanes.mu.Lock()
	defer d.lanes.mu.Unlock()
	return len(d.lanes.lanes) == 0
}

// newDeps builds the per-connection deps for i exactly as the dialer does.
func newDeps(t *testing.T, in InboundHandler) *interactiveDeps {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d, stop := newInteractiveDeps(ctx, in)
	t.Cleanup(func() { stop(); cancel() })
	return d
}

// releaseOnCleanup closes release at test end if the test has not, so a failed
// assertion before the explicit close cannot leave a lane worker blocked and hang
// newDeps' stop. Register it AFTER newDeps: cleanups run last-in first-out.
func releaseOnCleanup(t *testing.T, release chan struct{}) {
	t.Helper()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
}

func answerAckErrors(t *testing.T, a ackRec) map[string]string {
	t.Helper()
	if len(a.payload) != 1 {
		t.Fatalf("want an errors payload, got %+v", a)
	}
	resp, ok := a.payload[0].(ViewResponse)
	if !ok || resp.ResponseAction != "errors" {
		t.Fatalf("want response_action errors, got %#v", a.payload[0])
	}
	return resp.Errors
}

// ---- view_submission ACK ------------------------------------------------------

// The submission's single ACK carries the handler's ViewResponse, and nothing is
// ACKed before the handler has answered (no early empty ACK).
func TestHandleInteractiveSubmissionAckIsTheResponse(t *testing.T) {
	release := make(chan struct{})
	started := make(chan ViewSubmission, 1)
	views := funcViews(func(_ context.Context, v ViewSubmission) ViewResponse {
		started <- v
		<-release
		return ViewErrors("feedback", "Feedback is required")
	})
	i := &Interactive{Views: views}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}

	handleInteractive(context.Background(), ack, d, req("e1"), submitCB("U1", callbackRevise, "feedback"))
	sub := <-started
	if got := len(ack.snapshot()); got != 0 {
		t.Fatalf("a submission must not be ACKed before its handler answers, got %d acks", got)
	}
	if sub.SlackUserID != "U1" || sub.CallbackID != callbackRevise || sub.PrivateMetadata != "meta" || sub.ViewID != "V1" || sub.ViewHash != "h1" {
		t.Fatalf("submission mismapped: %+v", sub)
	}
	close(release)
	eventually(t, "the submission ACK", func() bool { return ack.count("e1") == 1 })

	acks := ack.snapshot()
	if errs := answerAckErrors(t, acks[0]); !reflect.DeepEqual(errs, map[string]string{"feedback": "Feedback is required"}) {
		t.Fatalf("ACK errors = %v", errs)
	}
}

// An empty response closes the modal: ACK with no payload, exactly once.
func TestHandleInteractiveEmptyResponseClosesWithNoPayload(t *testing.T) {
	i := &Interactive{Views: funcViews(func(context.Context, ViewSubmission) ViewResponse { return ViewResponse{} })}
	d := newDeps(t, i)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("e1"), submitCB("U1", callbackAnswer, "q0_text"))
	eventually(t, "the ACK", func() bool { return ack.count("e1") == 1 })
	if a := ack.snapshot()[0]; len(a.payload) != 0 {
		t.Fatalf("an empty response must ACK with no payload, got %+v", a.payload)
	}
}

// view_closed is ACKed and ignored: it never reaches the view handler.
func TestHandleInteractiveViewClosedAckedAndIgnored(t *testing.T) {
	var called atomic.Int32
	i := &Interactive{Views: funcViews(func(context.Context, ViewSubmission) ViewResponse { called.Add(1); return ViewResponse{} })}
	d := newDeps(t, i)
	ack := &fakeAcker{}
	cb := submitCB("U1", callbackAnswer, "q0_text")
	cb.Type = slack.InteractionTypeViewClosed
	handleInteractive(context.Background(), ack, d, req("e1"), cb)
	if ack.count("e1") != 1 || len(ack.snapshot()[0].payload) != 0 {
		t.Fatalf("view_closed must be ACKed once, empty: %+v", ack.snapshot())
	}
	if called.Load() != 0 || !lanesIdle(d) {
		t.Fatal("view_closed must not run a handler or use a lane")
	}
}

// With a plain InboundHandler (the Interactive assertion fails) laned block actions
// still run and a submission is ACKed empty at once.
func TestHandleInteractivePlainInboundDegrades(t *testing.T) {
	handled := make(chan BlockAction, 1)
	d := newDeps(t, funcInbound(func(_ context.Context, a BlockAction) { handled <- a }))
	ack := &fakeAcker{}

	handleInteractive(context.Background(), ack, d, req("e1"), pressCB("U1", ActionGateApprove))
	if a := <-handled; a.ActionID != ActionGateApprove {
		t.Fatalf("laned action not delivered: %+v", a)
	}
	handleInteractive(context.Background(), ack, d, req("e2"), submitCB("U1", callbackAnswer, "q0_text"))
	if ack.count("e2") != 1 || len(ack.snapshot()[1].payload) != 0 {
		t.Fatalf("submission must be ACKed empty immediately: %+v", ack.snapshot())
	}
}

// A request that carries no envelope id is never ACKed (acking an empty id is
// protocol garbage; see ackable).
func TestHandleInteractiveNeverAcksEmptyEnvelopeID(t *testing.T) {
	d := newDeps(t, funcInbound(func(context.Context, BlockAction) {}))
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, socketmode.Request{}, pressCB("U1", ActionLinkConfirm))
	if got := ack.snapshot(); len(got) != 0 {
		t.Fatalf("empty envelope id must not be ACKed: %+v", got)
	}
}

// ---- block action lanes -------------------------------------------------------

// A laned block action is ACKed BEFORE its handler runs, and the handler runs on a
// lane (not in the receive loop's call).
func TestHandleInteractiveLanedActionAcksThenRuns(t *testing.T) {
	log := &eventLog{}
	done := make(chan struct{})
	d := newDeps(t, funcInbound(func(_ context.Context, a BlockAction) {
		log.add("handle:" + a.ActionID)
		close(done)
	}))
	ack := &fakeAcker{log: log}
	handleInteractive(context.Background(), ack, d, req("e1"), pressCB("U1", ActionGateApprove))
	<-done
	if got, want := log.all(), []string{"ack:e1", "handle:" + ActionGateApprove}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// The transport stamps TriggerID and ReceivedAt on the laned BlockAction.
func TestHandleInteractiveLanedActionCarriesTriggerAndReceivedAt(t *testing.T) {
	clk := newFakeClock()
	ic := clk.clock()
	got := make(chan BlockAction, 1)
	i := &Interactive{Mux: InboundMux{funcInbound(func(_ context.Context, a BlockAction) { got <- a })}, clk: &ic}
	d := newDeps(t, i)
	handleInteractive(context.Background(), &fakeAcker{}, d, req("e1"), pressCB("U1", ActionQuestionAnswer))
	a := <-got
	if a.TriggerID != "trig" || !a.ReceivedAt.Equal(clk.Now()) || !a.Deadline().Equal(clk.Now().Add(2500*time.Millisecond)) {
		t.Fatalf("laned action missing trigger/receipt stamp: %+v", a)
	}
	if a.SlackUserID != "U1" || a.ChannelID != "D1" || a.MessageTS != "ts1" {
		t.Fatalf("laned action mismapped: %+v", a)
	}
}

// routeInteractive (the inline path) passes the trigger id through.
func TestRouteInteractivePassesTriggerID(t *testing.T) {
	rec := &recordingInbound{}
	routeInteractive(context.Background(), rec, pressCB("U1", ActionLinkConfirm))
	if len(rec.actions) != 1 || rec.actions[0].TriggerID != "trig" {
		t.Fatalf("TriggerID not passed through: %+v", rec.actions)
	}
}

// Non-PRD actions, the URL button and chat/link actions stay on today's inline path:
// delivered before handleInteractive returns, no lane ever started.
func TestHandleInteractiveNonLanedActionsStayInline(t *testing.T) {
	for _, id := range []string{ActionLinkConfirm, ActionGateOpen, ActionChatProposalCreate, "slack_chat_steer", "unknown_action", "slack_q_option_5", "slack_q_option_"} {
		t.Run(id, func(t *testing.T) {
			rec := &recordingInbound{}
			d := newDeps(t, rec)
			handleInteractive(context.Background(), &fakeAcker{}, d, req("e1"), pressCB("U1", id))
			if len(rec.actions) != 1 || rec.actions[0].ActionID != id {
				t.Fatalf("%s must be delivered inline, got %+v", id, rec.actions)
			}
			if !lanesIdle(d) {
				t.Fatalf("%s must not touch a lane", id)
			}
		})
	}
}

// Every gate id except the URL button, every question id and both live run card ids are laned.
func TestIsLanedAction(t *testing.T) {
	laned := []string{
		ActionGateApprove, ActionGateApproveRepo, ActionGateApproveOwn, ActionGateReject,
		ActionGateRejectNoReason, ActionGateRequestChanges, ActionQuestionAnswer,
		ActionCardCancel, ActionCardExtend,
	}
	for i := 0; i < 5; i++ {
		laned = append(laned, fmt.Sprintf("slack_q_option_%d", i))
	}
	for _, id := range laned {
		if !isLanedAction(id) {
			t.Errorf("%s must be laned", id)
		}
	}
	for _, id := range []string{ActionGateOpen, ActionLinkConfirm, ActionChatRunStart, "slack_q_option_5", "slack_card_other", ""} {
		if isLanedAction(id) {
			t.Errorf("%s must stay inline", id)
		}
	}
}

// A callback is split per action; each action reaches the mux exactly once, either
// inline or on the lane, never both.
func TestHandleInteractiveNoActionDeliveredTwice(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	d := newDeps(t, funcInbound(func(_ context.Context, a BlockAction) {
		mu.Lock()
		counts[a.ActionID]++
		mu.Unlock()
	}))
	ids := []string{ActionGateApprove, ActionLinkConfirm, "slack_q_option_2", ActionGateOpen, ActionQuestionAnswer, ActionGateRejectNoReason}
	handleInteractive(context.Background(), &fakeAcker{}, d, req("e1"), pressCB("U1", ids...))
	eventually(t, "lane drained", func() bool { return lanesIdle(d) })
	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		if counts[id] != 1 {
			t.Errorf("%s delivered %d times, want exactly 1", id, counts[id])
		}
	}
	if len(counts) != len(ids) {
		t.Errorf("unexpected deliveries: %v", counts)
	}
}

// One user's presses run strictly in order; a different user is not held up by it.
func TestLaneRunsOneUsersPressesInOrderAndUsersInParallel(t *testing.T) {
	var mu sync.Mutex
	var order []string
	releaseA := make(chan struct{})
	d := newDeps(t, funcInbound(func(_ context.Context, a BlockAction) {
		if a.SlackUserID == "UA" && a.Value == "0" {
			<-releaseA
		}
		mu.Lock()
		order = append(order, a.SlackUserID+a.Value)
		mu.Unlock()
	}))
	releaseOnCleanup(t, releaseA)
	ack := &fakeAcker{}
	for n := 0; n < 10; n++ {
		handleInteractive(context.Background(), ack, d, req(fmt.Sprintf("a%d", n)), pressValueCB("UA", ActionGateApprove, fmt.Sprint(n)))
	}
	handleInteractive(context.Background(), ack, d, req("b"), pressValueCB("UB", ActionGateApprove, "0"))
	// UB finishes while UA's first press is still blocked: lanes run in parallel.
	eventually(t, "UB ran while UA blocked", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 1 && order[0] == "UB0"
	})
	close(releaseA)
	eventually(t, "all presses ran", func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == 11 })
	mu.Lock()
	defer mu.Unlock()
	var a []string
	for _, o := range order {
		if strings.HasPrefix(o, "UA") {
			a = append(a, o)
		}
	}
	want := []string{"UA0", "UA1", "UA2", "UA3", "UA4", "UA5", "UA6", "UA7", "UA8", "UA9"}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("UA order = %v, want %v", a, want)
	}
}

// A slow laned handler never delays the next envelope's ACK: handleInteractive
// returns, and the next envelope is ACKed, while the first handler is still blocked.
func TestSlowLanedHandlerNeverDelaysNextAck(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	d := newDeps(t, funcInbound(func(_ context.Context, a BlockAction) {
		if a.SlackUserID == "U1" {
			started <- struct{}{}
			<-release
		}
	}))
	defer close(release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("e1"), pressCB("U1", ActionGateApprove))
	<-started
	handleInteractive(context.Background(), ack, d, req("e2"), pressCB("U1", ActionQuestionAnswer))
	handleInteractive(context.Background(), ack, d, req("e3"), pressCB("U2", ActionGateApprove))
	for _, e := range []string{"e1", "e2", "e3"} {
		if ack.count(e) != 1 {
			t.Fatalf("envelope %s not ACKed while a handler is blocked: %+v", e, ack.snapshot())
		}
	}
}

// A full lane (16 queued behind the running item) gets the ephemeral busy reply, off
// the receive loop; the admitted presses all still run.
func TestFullLaneGetsBusyReply(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var handled atomic.Int32
	eph := &ephRecorder{}
	i := &Interactive{Notices: eph, Mux: InboundMux{funcInbound(func(_ context.Context, a BlockAction) {
		if handled.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
	})}}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("e0"), pressCB("U1", ActionGateApprove))
	<-started
	for n := 1; n <= laneDepth; n++ {
		handleInteractive(context.Background(), ack, d, req(fmt.Sprintf("e%d", n)), pressCB("U1", ActionGateApprove))
	}
	if got := len(eph.snapshot()); got != 0 {
		t.Fatalf("no busy reply expected while the queue has room, got %d", got)
	}
	handleInteractive(context.Background(), ack, d, req("over"), pressCB("U1", ActionGateApprove))
	eventually(t, "busy ephemeral", func() bool { return len(eph.snapshot()) == 1 })
	if c := eph.snapshot()[0]; c.channel != "D1" || c.user != "U1" || c.text != busyText {
		t.Fatalf("busy reply = %+v", c)
	}
	if ack.count("over") != 1 {
		t.Fatal("the refused press must still be ACKed")
	}
	close(release)
	eventually(t, "17 admitted presses ran", func() bool { return handled.Load() == laneDepth+1 })
	time.Sleep(5 * time.Millisecond)
	if handled.Load() != laneDepth+1 {
		t.Fatalf("the refused press must not run, handled=%d", handled.Load())
	}
}

// With 8 other users' lanes active, a user with no lane gets the busy reply (block
// action) or the inline errors ACK (submission); a user who already has a lane can
// still queue.
func TestEightBusyLanesRefuseANinthUser(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 16)
	eph := &ephRecorder{}
	var viewCalls atomic.Int32
	i := &Interactive{
		Notices: eph,
		Views:   funcViews(func(context.Context, ViewSubmission) ViewResponse { viewCalls.Add(1); return ViewResponse{} }),
		Mux: InboundMux{funcInbound(func(_ context.Context, a BlockAction) {
			started <- a.SlackUserID
			<-release
		})},
	}
	d := newDeps(t, i)
	defer close(release)
	ack := &fakeAcker{}
	for n := 0; n < maxActiveLanes; n++ {
		handleInteractive(context.Background(), ack, d, req(fmt.Sprintf("p%d", n)), pressCB(fmt.Sprintf("U%d", n), ActionGateApprove))
		<-started
	}
	// A ninth user: block action -> busy ephemeral, never run.
	handleInteractive(context.Background(), ack, d, req("p9"), pressCB("U9", ActionGateApprove))
	eventually(t, "busy ephemeral for the 9th user", func() bool { return len(eph.snapshot()) == 1 })
	if c := eph.snapshot()[0]; c.user != "U9" || c.text != busyText {
		t.Fatalf("busy reply = %+v", c)
	}
	// A ninth user's submission: refused inline with the busy field error, once.
	handleInteractive(context.Background(), ack, d, req("s9"), submitCB("U9", callbackReject, "reason"))
	if ack.count("s9") != 1 {
		t.Fatalf("submission must be ACKed exactly once inline: %+v", ack.snapshot())
	}
	var sub ackRec
	for _, a := range ack.snapshot() {
		if a.envelope == "s9" {
			sub = a
		}
	}
	if errs := answerAckErrors(t, sub); errs["reason"] != busyText {
		t.Fatalf("busy errors = %v", errs)
	}
	if viewCalls.Load() != 0 {
		t.Fatal("a refused submission must never run its handler")
	}
	// A user who already has a lane still queues (no busy reply).
	handleInteractive(context.Background(), ack, d, req("q3"), pressCB("U3", ActionQuestionAnswer))
	time.Sleep(5 * time.Millisecond)
	if got := len(eph.snapshot()); got != 1 {
		t.Fatalf("an existing lane must queue, not get busy; ephemerals=%d", got)
	}
}

// A submission arriving while the same user's lane is running an operation that
// outlasts the full 3 s window is ACKed busy at admission, inline, exactly once,
// and never later by the guard.
func TestSubmissionRefusedBusyWhileLaneRunsLongOperation(t *testing.T) {
	clk := newFakeClock()
	ic := clk.clock()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var viewCalls atomic.Int32
	i := &Interactive{
		clk:   &ic,
		Views: funcViews(func(context.Context, ViewSubmission) ViewResponse { viewCalls.Add(1); return ViewResponse{} }),
		Mux: InboundMux{funcInbound(func(context.Context, BlockAction) {
			started <- struct{}{}
			<-release
		})},
	}
	d := newDeps(t, i)
	defer close(release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("press"), pressCB("U1", ActionGateApprove))
	<-started
	clk.Advance(3 * time.Second) // the operation has now outlasted Slack's window

	handleInteractive(context.Background(), ack, d, req("sub"), submitCB("U1", callbackRevise, "feedback"))
	if ack.count("sub") != 1 {
		t.Fatalf("the submission must be ACKed at admission, inline: %+v", ack.snapshot())
	}
	var sub ackRec
	for _, a := range ack.snapshot() {
		if a.envelope == "sub" {
			sub = a
		}
	}
	if errs := answerAckErrors(t, sub); errs["feedback"] != busyText {
		t.Fatalf("busy errors = %v", errs)
	}
	clk.Advance(10 * time.Second)
	if ack.count("sub") != 1 || viewCalls.Load() != 0 {
		t.Fatalf("exactly one ACK and no handler run expected: acks=%d calls=%d", ack.count("sub"), viewCalls.Load())
	}
}

// An over-limit submission gets exactly one errors ACK and uses no lane.
func TestOverLimitSubmissionGetsOneErrorsAck(t *testing.T) {
	lim := NewLimiter()
	for n := 0; n < inboundMax; n++ {
		lim.Allow("U1")
	}
	var viewCalls atomic.Int32
	i := &Interactive{
		Limiter: lim,
		Views:   funcViews(func(context.Context, ViewSubmission) ViewResponse { viewCalls.Add(1); return ViewResponse{} }),
		Mux:     InboundMux{funcInbound(func(context.Context, BlockAction) {})},
	}
	d := newDeps(t, i)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("s1"), submitCB("U1", callbackAnswer, "q0_choice", "q0_text"))
	if ack.count("s1") != 1 {
		t.Fatalf("want exactly one ACK: %+v", ack.snapshot())
	}
	if errs := answerAckErrors(t, ack.snapshot()[0]); errs["q0_choice"] != tooManyText {
		t.Fatalf("over-limit errors = %v", errs)
	}
	if viewCalls.Load() != 0 || !lanesIdle(d) {
		t.Fatal("an over-limit submission must not run or take a lane")
	}
}

// Over-limit block actions are not newly limited by the transport (Approve and
// Reject-without-reason stay unlimited): even with the budget spent they run.
func TestGateButtonsAreNotNewlyLimited(t *testing.T) {
	lim := NewLimiter()
	for n := 0; n < inboundMax+5; n++ {
		lim.Allow("U1")
	}
	done := make(chan struct{})
	i := &Interactive{Limiter: lim, Mux: InboundMux{funcInbound(func(context.Context, BlockAction) { close(done) })}}
	d := newDeps(t, i)
	handleInteractive(context.Background(), &fakeAcker{}, d, req("e1"), pressCB("U1", ActionGateApprove))
	<-done
}

// A blocked submission handler gets exactly one empty ACK from the guard at
// received_at+2.5 s. Only views.open and the ACK are bound to that window (owner decision A1),
// so the handler's own context carries no 2.5 s deadline and is still live after the guard
// fired; its write (on writeContext) completes, and its late response is not ACKed again.
func TestBlockedSubmissionGuardAcksEmptyOnceAndWriteStillCompletes(t *testing.T) {
	clk := newFakeClock()
	ic := clk.clock()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	type outcome struct {
		reqErr, writeErr error
		deadline         time.Time
		hasDeadline      bool
	}
	result := make(chan outcome, 1)
	i := &Interactive{
		clk: &ic,
		Views: funcViews(func(ctx context.Context, _ ViewSubmission) ViewResponse {
			started <- struct{}{}
			<-release // a slow pre-write read
			wctx, cancel := writeContext(ctx)
			defer cancel()
			dl, ok := ctx.Deadline()
			result <- outcome{reqErr: ctx.Err(), writeErr: wctx.Err(), deadline: dl, hasDeadline: ok}
			return ViewErrors("feedback", "late")
		}),
		Mux: InboundMux{funcInbound(func(context.Context, BlockAction) {})},
	}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("sub"), submitCB("U1", callbackRevise, "feedback"))
	<-started
	clk.Advance(2499 * time.Millisecond)
	if ack.count("sub") != 0 {
		t.Fatal("the guard must not fire before received_at+2.5s")
	}
	clk.Advance(time.Millisecond)
	if ack.count("sub") != 1 || len(ack.snapshot()[0].payload) != 0 {
		t.Fatalf("want exactly one empty guard ACK at 2.5 s: %+v", ack.snapshot())
	}
	close(release)
	o := <-result
	if o.reqErr != nil {
		t.Errorf("the handler context must outlive the 2.5 s guard, got %v", o.reqErr)
	}
	if o.hasDeadline && time.Until(o.deadline) < 30*time.Second {
		t.Errorf("the handler context must carry no 2.5 s deadline, got one in %v", time.Until(o.deadline))
	}
	if o.writeErr != nil {
		t.Errorf("the write context must survive the request deadline, got %v", o.writeErr)
	}
	eventually(t, "lane retired", func() bool { return lanesIdle(d) })
	if ack.count("sub") != 1 {
		t.Fatalf("the late response must not ACK again: %+v", ack.snapshot())
	}
}

// notifyingViews is a view handler that never looks at a clock: lateness is the transport's
// call, reported through NotifyLateRefusal.
type notifyingViews struct {
	funcViews
	mu       sync.Mutex
	notified int
	lost     ViewResponse
	ctxErr   error
}

func (n *notifyingViews) NotifyLateRefusal(ctx context.Context, _ ViewSubmission, lost ViewResponse) {
	n.mu.Lock()
	n.notified++
	n.lost = lost
	n.ctxErr = ctx.Err()
	n.mu.Unlock()
}

func (n *notifyingViews) count() int { n.mu.Lock(); defer n.mu.Unlock(); return n.notified }

// runLateRefusalCase drives one submission whose handler returns resp. The guard is fired
// first when guardFirst, via the fake clock, before the handler is released.
func runLateRefusalCase(t *testing.T, resp ViewResponse, guardFirst bool) (*fakeAcker, *notifyingViews) {
	t.Helper()
	clk := newFakeClock()
	ic := clk.clock()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	views := &notifyingViews{funcViews: func(context.Context, ViewSubmission) ViewResponse {
		started <- struct{}{}
		<-release
		return resp
	}}
	i := &Interactive{clk: &ic, Views: views, Mux: InboundMux{funcInbound(func(context.Context, BlockAction) {})}}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("sub"), submitCB("U1", callbackRevise, "feedback"))
	<-started
	if guardFirst {
		clk.Advance(interactiveBudget)
	}
	close(release)
	eventually(t, "lane retired", func() bool { return lanesIdle(d) })
	return ack, views
}

// B1 (b): the guard fires before the handler's refusal is sent. The refusal is dropped, so the
// handler is asked to tell the submitter: exactly one notice, and no second ACK.
func TestLateRefusalAfterGuardNotifiesOnce(t *testing.T) {
	ack, views := runLateRefusalCase(t, ViewErrors("feedback", "nope"), true)
	if ack.count("sub") != 1 || len(ack.snapshot()[0].payload) != 0 {
		t.Fatalf("want the one empty guard ACK: %+v", ack.snapshot())
	}
	if views.count() != 1 {
		t.Fatalf("notices = %d, want 1", views.count())
	}
	if views.ctxErr != nil {
		t.Fatalf("the notice context must be fresh, got %v", views.ctxErr)
	}
}

// A refusal that wins the race rides the ACK as its field errors and needs no notice.
func TestRefusalBeforeGuardCarriesErrorsAndNoNotice(t *testing.T) {
	ack, views := runLateRefusalCase(t, ViewErrors("feedback", "nope"), false)
	snap := ack.snapshot()
	if len(snap) != 1 || answerAckErrors(t, snap[0])["feedback"] != "nope" {
		t.Fatalf("want one errors ACK: %+v", snap)
	}
	if views.count() != 0 {
		t.Fatalf("notices = %d, want 0", views.count())
	}
}

// The lost response itself is handed to the notifier, so it can say why the form wasn't sent.
func TestLateRefusalPassesTheLostResponse(t *testing.T) {
	_, views := runLateRefusalCase(t, ViewErrors("feedback", "nope"), true)
	if views.lost.Errors["feedback"] != "nope" {
		t.Fatalf("lost response = %+v", views.lost)
	}
}

// B7: the guard is armed for the time left until received_at+2.5 s on the clock at arm time, not a
// fresh 2.5 s, so a submission that waited before arming is still ACKed within Slack's window.
func TestGuardArmedForTheTimeLeft(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waited  time.Duration
		fireAt  time.Duration // after arming
		notYet  time.Duration
		instant bool
	}{
		{name: "two seconds already spent", waited: 2 * time.Second, fireAt: 500 * time.Millisecond, notYet: 499 * time.Millisecond},
		{name: "deadline already past", waited: 3 * time.Second, instant: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newFakeClock()
			ic := clk.clock()
			release := make(chan struct{})
			i := &Interactive{clk: &ic, Views: funcViews(func(context.Context, ViewSubmission) ViewResponse {
				<-release
				return ViewResponse{}
			}), Mux: InboundMux{funcInbound(func(context.Context, BlockAction) {})}}
			d := newDeps(t, i)
			releaseOnCleanup(t, release)
			ack := &fakeAcker{}
			receivedAt := ic.now().Add(-tc.waited)
			handleViewSubmission(context.Background(), ack, d, req("sub"), submitCB("U1", callbackRevise, "feedback"), receivedAt)
			if tc.instant {
				clk.Advance(0)
			} else {
				clk.Advance(tc.notYet)
				if ack.count("sub") != 0 {
					t.Fatal("the guard fired before the time left")
				}
				clk.Advance(tc.fireAt - tc.notYet)
			}
			if ack.count("sub") != 1 {
				t.Fatalf("want the guard ACK at received_at+2.5 s: %+v", ack.snapshot())
			}
		})
	}
}

// An empty (success or uncertain) response that loses to the guard has nothing to add.
func TestLateEmptyResponseNoNotice(t *testing.T) {
	ack, views := runLateRefusalCase(t, ViewResponse{}, true)
	if ack.count("sub") != 1 || views.count() != 0 {
		t.Fatalf("acks=%+v notices=%d", ack.snapshot(), views.count())
	}
}

// A handler panic still ACKs the submission (empty) and leaves the lane usable.
func TestSubmissionHandlerPanicStillAcks(t *testing.T) {
	i := &Interactive{Views: funcViews(func(context.Context, ViewSubmission) ViewResponse { panic("boom") })}
	d := newDeps(t, i)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("sub"), submitCB("U1", callbackRevise, "feedback"))
	eventually(t, "ACK after panic", func() bool { return ack.count("sub") == 1 })
	eventually(t, "lane retired", func() bool { return lanesIdle(d) })
}

// ---- shutdown -----------------------------------------------------------------

// On socket exit the lanes are stopped: queued, unstarted items are dropped, the
// running item completes, and nothing new is admitted.
func TestLaneStopDropsQueuedAndLetsRunningFinish(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var ran atomic.Int32
	var completed atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, stop := newInteractiveDeps(ctx, funcInbound(func(context.Context, BlockAction) {
		if ran.Add(1) == 1 {
			started <- struct{}{}
			<-release
			completed.Add(1)
		}
	}))
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}
	handleInteractive(ctx, ack, d, req("e0"), pressCB("U1", ActionGateApprove))
	<-started
	for n := 1; n <= 3; n++ {
		handleInteractive(ctx, ack, d, req(fmt.Sprintf("e%d", n)), pressCB("U1", ActionGateApprove))
	}
	stop() // the socket exited
	handleInteractive(ctx, ack, d, req("late"), pressCB("U2", ActionGateApprove))
	close(release)
	eventually(t, "lane retired", func() bool { return lanesIdle(d) })
	if ran.Load() != 1 || completed.Load() != 1 {
		t.Fatalf("running item must complete and queued items must be dropped: ran=%d completed=%d", ran.Load(), completed.Load())
	}
}

// ---- views.open budget --------------------------------------------------------

// A queued press whose trigger has expired opens no modal and tells the user.
func TestQueuedPressWithExpiredTriggerOpensNoModal(t *testing.T) {
	clk := newFakeClock()
	ic := clk.clock()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var opens atomic.Int32
	eph := &ephRecorder{}
	i := &Interactive{
		clk:     &ic,
		Notices: eph,
		Opener:  openerFunc(func(context.Context, string, slack.ModalViewRequest) error { opens.Add(1); return nil }),
	}
	var first atomic.Bool
	secondDone := make(chan error, 1)
	i.Mux = InboundMux{funcInbound(func(ctx context.Context, a BlockAction) {
		if a.ActionID == ActionGateApprove && first.CompareAndSwap(false, true) {
			started <- struct{}{}
			<-release
			return
		}
		secondDone <- i.OpenModal(ctx, a, slack.ModalViewRequest{})
	})}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("e1"), pressCB("U1", ActionGateApprove))
	<-started
	handleInteractive(context.Background(), ack, d, req("e2"), pressCB("U1", ActionQuestionAnswer))
	clk.Advance(2400 * time.Millisecond) // 100 ms of the 2.5 s budget left
	close(release)
	if err := <-secondDone; !errors.Is(err, errOpenTooLate) {
		t.Fatalf("OpenModal err = %v, want errOpenTooLate", err)
	}
	if opens.Load() != 0 {
		t.Fatal("an expired trigger must not call views.open")
	}
	if got := eph.snapshot(); len(got) != 1 || got[0].text != openTooLateText || got[0].user != "U1" || got[0].channel != "D1" {
		t.Fatalf("too-late ephemeral = %+v", got)
	}
}

// views.open runs under a context cancelled at received_at+2.5 s; a failed open
// posts the "couldn't open" ephemeral.
func TestViewsOpenIsCancelledAtTheDeadline(t *testing.T) {
	clk := newFakeClock()
	ic := clk.clock()
	eph := &ephRecorder{}
	// opening carries the opener's context, so one bounded select both waits for views.open and
	// receives the context it was given.
	opening := make(chan context.Context, 1)
	i := &Interactive{
		clk:     &ic,
		Notices: eph,
		Opener: openerFunc(func(ctx context.Context, trigger string, _ slack.ModalViewRequest) error {
			if trigger != "trig" {
				return fmt.Errorf("trigger %q not passed through", trigger)
			}
			opening <- ctx
			<-ctx.Done()
			return ctx.Err()
		}),
	}
	done := make(chan error, 1)
	i.Mux = InboundMux{funcInbound(func(ctx context.Context, a BlockAction) { done <- i.OpenModal(ctx, a, slack.ModalViewRequest{}) })}
	d := newDeps(t, i)
	handleInteractive(context.Background(), &fakeAcker{}, d, req("e1"), pressCB("U1", ActionQuestionAnswer))
	var ctx context.Context
	select {
	case ctx = <-opening:
	case err := <-done:
		t.Fatalf("OpenModal returned before views.open started: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("views.open was never called")
	}
	clk.Advance(2499 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("views.open must not be cancelled before the deadline")
	}
	clk.Advance(time.Millisecond)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OpenModal err = %v, want the cancelled open", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OpenModal did not return after the deadline")
	}
	if got := eph.snapshot(); len(got) != 1 || got[0].text != openFailedText {
		t.Fatalf("open-failure ephemeral = %+v", got)
	}
}

// A successful open posts nothing.
func TestOpenModalSuccessIsQuiet(t *testing.T) {
	eph := &ephRecorder{}
	var gotTrigger string
	i := &Interactive{Notices: eph, Opener: openerFunc(func(_ context.Context, trig string, _ slack.ModalViewRequest) error { gotTrigger = trig; return nil })}
	a := BlockAction{SlackUserID: "U1", ChannelID: "D1", TriggerID: "T9", ReceivedAt: time.Now()}
	if err := i.OpenModal(context.Background(), a, slack.ModalViewRequest{}); err != nil {
		t.Fatal(err)
	}
	if gotTrigger != "T9" || len(eph.snapshot()) != 0 {
		t.Fatalf("trigger=%q ephemerals=%+v", gotTrigger, eph.snapshot())
	}
}

func TestWriteContextOutlivesRequestContext(t *testing.T) {
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "v"))
	cancel()
	w, wcancel := writeContext(parent)
	defer wcancel()
	if w.Err() != nil {
		t.Fatalf("write ctx must not inherit cancellation: %v", w.Err())
	}
	if w.Value(ctxKey{}) != "v" {
		t.Fatal("write ctx must keep the request's values")
	}
	dl, ok := w.Deadline()
	if !ok || time.Until(dl) > writeTimeout || time.Until(dl) < writeTimeout-2*time.Second {
		t.Fatalf("write ctx must carry its own ~10s timeout, deadline=%v ok=%v", dl, ok)
	}
}

type ctxKey struct{}

// ---- busy block ids -----------------------------------------------------------

func TestBusyBlockID(t *testing.T) {
	vals := func(ids ...string) map[string]map[string]slack.BlockAction {
		m := map[string]map[string]slack.BlockAction{}
		for _, id := range ids {
			m[id] = nil
		}
		return m
	}
	for name, tc := range map[string]struct {
		sub  ViewSubmission
		want string
	}{
		"answer with choice block":  {ViewSubmission{CallbackID: callbackAnswer, Values: vals("q0_choice", "q0_text", "q1_text")}, "q0_choice"},
		"answer text-only view":     {ViewSubmission{CallbackID: callbackAnswer, Values: vals("q0_text")}, "q0_text"},
		"revise":                    {ViewSubmission{CallbackID: callbackRevise, Values: vals("milestone", "feedback")}, "feedback"},
		"reject":                    {ViewSubmission{CallbackID: callbackReject, Values: vals("reason")}, "reason"},
		"unknown: first block id":   {ViewSubmission{CallbackID: "other", Values: vals("zz", "bb", "mm")}, "bb"},
		"unknown, empty state":      {ViewSubmission{CallbackID: "other"}, ""},
		"answer, nil state is text": {ViewSubmission{CallbackID: callbackAnswer}, "q0_text"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := busyBlockID(tc.sub); got != tc.want {
				t.Fatalf("busyBlockID = %q, want %q", got, tc.want)
			}
		})
	}
}

// The busy refusal for a text-only Answer modal targets q0_text, end to end.
func TestBusyRefusalOnTextOnlyAnswerViewTargetsQ0Text(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	i := &Interactive{
		Views: funcViews(func(context.Context, ViewSubmission) ViewResponse { return ViewResponse{} }),
		Mux:   InboundMux{funcInbound(func(context.Context, BlockAction) { started <- struct{}{}; <-release })},
	}
	d := newDeps(t, i)
	defer close(release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("p"), pressCB("U1", ActionGateApprove))
	<-started
	handleInteractive(context.Background(), ack, d, req("s"), submitCB("U1", callbackAnswer, "q0_text"))
	var sub ackRec
	for _, a := range ack.snapshot() {
		if a.envelope == "s" {
			sub = a
		}
	}
	if errs := answerAckErrors(t, sub); !reflect.DeepEqual(errs, map[string]string{"q0_text": busyText}) {
		t.Fatalf("errors = %v", errs)
	}
}

// ---- limiter ------------------------------------------------------------------

// One budget across surfaces: thread replies (Replier) and view submissions draw on
// the SAME per-user window, so 10 + 10 spends the 20 and the next of either is
// refused; the window resets one minute after its first event.
func TestLimiterIsSharedAcrossReplierAndSubmissions(t *testing.T) {
	lim := NewLimiter()
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	r := NewReplier(fs, sub, &fakePoster{}, nil)
	r.SetLimiter(lim)

	var viewCalls atomic.Int32
	i := &Interactive{
		Limiter: lim,
		Views:   funcViews(func(context.Context, ViewSubmission) ViewResponse { viewCalls.Add(1); return ViewResponse{} }),
		Mux:     InboundMux{funcInbound(func(context.Context, BlockAction) {})},
	}
	d := newDeps(t, i)
	ack := &fakeAcker{}

	for n := 0; n < 10; n++ {
		r.HandleMessage(context.Background(), reply("x")) // user "Uauth"
	}
	for n := 0; n < 10; n++ {
		id := fmt.Sprintf("s%d", n)
		handleInteractive(context.Background(), ack, d, req(id), submitCB("Uauth", callbackRevise, "feedback"))
		eventually(t, "submission "+id+" handled", func() bool { return ack.count(id) == 1 && lanesIdle(d) })
	}
	if len(sub.submitted) != 10 || viewCalls.Load() != 10 {
		t.Fatalf("within budget: replies=%d submissions=%d, want 10 and 10", len(sub.submitted), viewCalls.Load())
	}
	// The 21st event of either kind is refused.
	r.HandleMessage(context.Background(), reply("one too many"))
	if len(sub.submitted) != 10 {
		t.Fatalf("a reply past the shared budget must be dropped, got %d submits", len(sub.submitted))
	}
	handleInteractive(context.Background(), ack, d, req("over"), submitCB("Uauth", callbackRevise, "feedback"))
	if ack.count("over") != 1 || viewCalls.Load() != 10 {
		t.Fatalf("the over-budget submission must get one errors ACK and not run: acks=%d calls=%d", ack.count("over"), viewCalls.Load())
	}
}

func TestLimiterWindowResets(t *testing.T) {
	clk := newFakeClock()
	lim := NewLimiter()
	lim.now = clk.Now
	for n := 0; n < inboundMax; n++ {
		if !lim.Allow("U1") {
			t.Fatalf("event %d within the budget refused", n+1)
		}
	}
	if lim.Allow("U1") {
		t.Fatal("event beyond the budget allowed")
	}
	if !lim.Allow("U2") {
		t.Fatal("budgets are per user")
	}
	clk.Advance(inboundWindow) // exactly the reset instant: still the same window
	if lim.Allow("U1") {
		t.Fatal("the window must not reset before a full minute has passed")
	}
	clk.Advance(time.Second)
	if !lim.Allow("U1") {
		t.Fatal("the window must reset one minute after its first event")
	}
	lim.mu.Lock()
	n := len(lim.windows)
	lim.mu.Unlock()
	if n != 1 {
		t.Fatalf("expired windows must be pruned, have %d", n)
	}
}

// ---- wiring -------------------------------------------------------------------

// The dialer's type assertion reaches an Interactive's collaborators; a plain
// handler gets none.
func TestNewInteractiveDepsReadsInteractive(t *testing.T) {
	lim := NewLimiter()
	views := ViewRouter{}
	i := NewInteractive(InboundMux{}, lim, views, &fakePoster{})
	if i.Notices == nil {
		t.Fatal("poster must supply the notices")
	}
	d := newDeps(t, i)
	if d.limiter != lim || d.views == nil || d.notices == nil || d.inbound != InboundHandler(i) {
		t.Fatalf("deps not wired from the Interactive: %+v", d)
	}
	plain := newDeps(t, funcInbound(func(context.Context, BlockAction) {}))
	if plain.views != nil || plain.limiter != nil || plain.notices != nil || plain.lanes == nil {
		t.Fatalf("plain handler deps: %+v", plain)
	}
}

type openingPoster struct{ fakePoster }

func (*openingPoster) OpenView(context.Context, string, slack.ModalViewRequest) error { return nil }

func TestNewInteractiveTakesOpenerFromPoster(t *testing.T) {
	if i := NewInteractive(nil, nil, nil, &openingPoster{}); i.Opener == nil || i.Notices == nil {
		t.Fatalf("poster with OpenView must become the opener: %+v", i)
	}
	if i := NewInteractive(nil, nil, nil, &fakePoster{}); i.Opener != nil {
		t.Fatal("a poster without OpenView must leave Opener nil")
	}
}

// The production poster satisfies ViewOpener (and the Poster interface is unchanged).
func TestProductionPosterIsAViewOpener(t *testing.T) {
	p := NewPoster(func(context.Context) (string, error) { return "", nil }, nil, nil)
	if _, ok := p.(ViewOpener); !ok {
		t.Fatal("*slackPoster must implement ViewOpener")
	}
}

func TestViewRouterRoutesByCallbackID(t *testing.T) {
	r := ViewRouter{
		callbackAnswer: funcViews(func(context.Context, ViewSubmission) ViewResponse { return ViewErrors("q0_text", "a") }),
		callbackReject: funcViews(func(context.Context, ViewSubmission) ViewResponse { return ViewErrors("reason", "r") }),
	}
	if got := r.HandleViewSubmission(context.Background(), ViewSubmission{CallbackID: callbackReject}); got.Errors["reason"] != "r" {
		t.Fatalf("routed to the wrong responder: %+v", got)
	}
	if got := r.HandleViewSubmission(context.Background(), ViewSubmission{CallbackID: "nope"}); !got.isEmpty() {
		t.Fatalf("an unregistered callback_id must close the modal: %+v", got)
	}
}

// ---- private_metadata ---------------------------------------------------------

func TestViewMetadataRoundTripQuestion(t *testing.T) {
	in := ViewMetadata{Kind: "answer", RunID: uuid.NewString(), ChannelID: "D1", MessageTS: "1.2", RootTS: "1.0", QuestionID: uuid.NewString()}
	s, err := EncodeViewMetadata(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"v":1`, `"kind":"answer"`, `"run_id"`, `"channel_id"`, `"message_ts"`, `"root_ts"`, `"question_id"`} {
		if !strings.Contains(s, key) {
			t.Errorf("encoded metadata missing %s: %s", key, s)
		}
	}
	if strings.Contains(s, "gate_ts") || strings.Contains(s, "gate_revision") {
		t.Errorf("question metadata must not carry gate keys: %s", s)
	}
	out, err := DecodeViewMetadata(s)
	if err != nil {
		t.Fatal(err)
	}
	in.V = 1
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}
}

func TestViewMetadataRoundTripGate(t *testing.T) {
	rev := int64(0) // revision 0 must survive (a pointer, not omitempty-lost)
	in := ViewMetadata{Kind: "revise", RunID: uuid.NewString(), ChannelID: "D1", MessageTS: "1.2", RootTS: "1.0", GateTS: "1.5", GateRevision: &rev}
	s, err := EncodeViewMetadata(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s, `"gate_ts":"1.5"`) || !strings.Contains(s, `"gate_revision":0`) || strings.Contains(s, "question_id") {
		t.Fatalf("gate metadata keys wrong: %s", s)
	}
	out, err := DecodeViewMetadata(s)
	if err != nil {
		t.Fatal(err)
	}
	if out.GateRevision == nil || *out.GateRevision != 0 || out.GateTS != "1.5" || out.V != 1 {
		t.Fatalf("round trip: %+v", out)
	}
}

func TestViewMetadataBounds(t *testing.T) {
	big := ViewMetadata{Kind: "answer", RunID: strings.Repeat("r", 600)}
	if _, err := EncodeViewMetadata(big); !errors.Is(err, ErrViewMetadata) {
		t.Fatalf("encode over 512 bytes must be refused, got %v", err)
	}
	// Exactly 512 bytes encodes and decodes; one more does not.
	base := ViewMetadata{Kind: "answer"}
	s0, _ := EncodeViewMetadata(base)
	base.RunID = strings.Repeat("r", maxViewMetadataBytes-len(s0))
	s, err := EncodeViewMetadata(base)
	if err != nil || len(s) != maxViewMetadataBytes {
		t.Fatalf("a 512-byte metadata must encode: len=%d err=%v", len(s), err)
	}
	if _, err := DecodeViewMetadata(s); err != nil {
		t.Fatalf("a 512-byte metadata must decode: %v", err)
	}
	if _, err := DecodeViewMetadata(s + " "); !errors.Is(err, ErrViewMetadata) {
		t.Fatalf("decode over 512 bytes must be refused, got %v", err)
	}
	for name, raw := range map[string]string{
		"empty":           "",
		"not json":        "{not json",
		"array":           `[1,2]`,
		"wrong type":      `{"v":"1"}`,
		"missing version": `{"kind":"answer"}`,
		"future version":  `{"v":2,"kind":"answer"}`,
		"version zero":    `{"v":0}`,
	} {
		if _, err := DecodeViewMetadata(raw); !errors.Is(err, ErrViewMetadata) {
			t.Errorf("%s: want ErrViewMetadata, got %v", name, err)
		}
	}
}

// A response too large for slack-go's 20 KB ACK limit is replaced by an empty ACK:
// the envelope is ACKed exactly once and the modal closes.
func TestOversizedViewResponseAcksEmptyOnce(t *testing.T) {
	i := &Interactive{
		Views: funcViews(func(context.Context, ViewSubmission) ViewResponse {
			return ViewErrors("feedback", strings.Repeat("x", 21000))
		}),
	}
	d := newDeps(t, i)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("big"), submitCB("U1", callbackRevise, "feedback"))
	eventually(t, "the submission ACK", func() bool { return ack.count("big") >= 1 })
	eventually(t, "lane retired", func() bool { return lanesIdle(d) })
	acks := ack.snapshot()
	if len(acks) != 1 || len(acks[0].payload) != 0 {
		t.Fatalf("want exactly one empty ACK, got %+v", acks)
	}
}

// A busy refusal with no block to attach to ACKs empty, never errors:{"": ...}.
func TestBusyRefusalWithNoBlockIDAcksEmpty(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	i := &Interactive{
		Views: funcViews(func(context.Context, ViewSubmission) ViewResponse { return ViewResponse{} }),
		Mux:   InboundMux{funcInbound(func(context.Context, BlockAction) { started <- struct{}{}; <-release })},
	}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}
	handleInteractive(context.Background(), ack, d, req("p"), pressCB("U1", ActionGateApprove))
	<-started
	handleInteractive(context.Background(), ack, d, req("s"), submitCB("U1", "unknown_callback"))
	if ack.count("s") != 1 {
		t.Fatalf("want one ACK for the submission, got %+v", ack.snapshot())
	}
	for _, a := range ack.snapshot() {
		if a.envelope == "s" && len(a.payload) != 0 {
			t.Fatalf("want an empty ACK, got %#v", a.payload)
		}
	}
}
