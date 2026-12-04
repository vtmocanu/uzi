package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

// Interactive transport (PRD #4847 module 1).
//
// The receive loop never runs a PRD handler. It stamps the envelope, ACKs, and
// either runs today's inline path (everything that is not laned) or hands the item
// to a bounded per-Slack-user lane:
//
//   - block actions whose id is a gate action (isGateAction, never the URL button
//     slack_gate_open) or a question action (isQuestionAction) run on the pressing
//     user's lane, AFTER the ACK;
//   - a view_submission is admitted to its user's lane only when that lane is idle
//     and a lane slot is free, and its ACK is the lane worker's ViewResponse (or a
//     guard's empty ACK at received_at+2.5 s, or the inline busy refusal);
//   - view_closed is ACKed and ignored;
//   - everything else (Events API messages, the Linker, ChatActions including
//     Steer, URL buttons and every other block action) keeps the inline path.
//
// A block_actions callback is SPLIT per action: each action is delivered either to
// a lane or inline, never both, and the actions of one callback are not ordered
// across the two paths (Slack sends one action per callback in practice).

const (
	// interactiveBudget is how long after receipt a handler may still count on
	// Slack: its 3 s window covers both the ACK and a trigger_id, and we keep 0.5 s
	// of margin for the network.
	interactiveBudget = 2500 * time.Millisecond
	// minOpenBudget is the least time that must remain for views.open to be worth
	// attempting; below it the trigger is as good as expired.
	minOpenBudget = 300 * time.Millisecond

	// laneDepth bounds one user's FIFO of queued (not yet running) items.
	laneDepth = 16
	// maxActiveLanes bounds how many users' lanes run at once. Each active lane is
	// one goroutine; there is no goroutine per envelope.
	maxActiveLanes = 8
	// laneHandlerTimeout bounds one laned block-action handler, so a hung
	// dependency cannot pin one of the 8 lanes forever. Handlers run on their own
	// context (not the socket's), so a reconnect does not cut them off.
	laneHandlerTimeout = time.Minute
	// noticeQueueDepth bounds the busy-notice queue; a full queue drops the notice.
	noticeQueueDepth = 16
	// ackTimeout bounds one socket-mode ACK write.
	ackTimeout = 5 * time.Second
	// writeTimeout bounds a handler's Slack/DB write made through writeContext.
	writeTimeout = 10 * time.Second

	maxViewMetadataBytes = 512
	viewMetadataVersion  = 1

	busyText         = "uzi is busy, try again"
	tooManyText      = "Too many requests, try again in a minute"
	openTooLateText  = "That took too long, press again"
	openFailedText   = "Couldn't open the form — press the button again, or open the run in uzi."
	callbackAnswer   = CallbackAnswer
	callbackRevise   = "uzi_revise"
	callbackReject   = "uzi_reject"
	blockAnswerPick  = "q0_choice"
	blockAnswerText  = "q0_text"
	blockReviseInput = "feedback"
	blockRejectInput = "reason"
)

// Question card action ids (PRD #4847 module 2 owns their handler; the transport
// needs the ids now to lane them). Option i of a one-click question is
// ActionQuestionOptionPrefix + i for i in 0..4.
const (
	ActionQuestionOptionPrefix = "slack_q_option_"
	ActionQuestionAnswer       = "slack_q_answer"
	maxQuestionOptionButtons   = 5
)

// isQuestionAction reports whether an action id is one of the question card's
// buttons: slack_q_option_0 .. slack_q_option_4, or slack_q_answer.
func isQuestionAction(actionID string) bool {
	if actionID == ActionQuestionAnswer {
		return true
	}
	for i := 0; i < maxQuestionOptionButtons; i++ {
		if actionID == fmt.Sprintf("%s%d", ActionQuestionOptionPrefix, i) {
			return true
		}
	}
	return false
}

// isLanedAction reports whether a block action runs on its user's lane rather than
// inline: a gate button (except the URL button), a question button or a live run card
// button (PRD #4846).
func isLanedAction(actionID string) bool {
	return isGateAction(actionID) || isQuestionAction(actionID) || isCardAction(actionID)
}

// ViewSubmission is one modal submission, resolved from a Socket Mode envelope.
// SlackUserID is the authenticated envelope user (cb.User.ID), never a value read
// from the view; PrivateMetadata is only a routing hint (see ViewMetadata).
type ViewSubmission struct {
	SlackUserID     string
	CallbackID      string
	ViewID          string
	ViewHash        string
	PrivateMetadata string
	// Values is view.state.values: block id -> action id -> the submitted element.
	Values     map[string]map[string]slack.BlockAction
	ReceivedAt time.Time
}

// Deadline is when the submission's ACK budget runs out.
func (v ViewSubmission) Deadline() time.Time { return v.ReceivedAt.Add(interactiveBudget) }

// ViewResponse is the ACK payload of a view_submission: empty closes the modal;
// otherwise it is {response_action: "errors", errors: {block_id: message}}.
type ViewResponse struct {
	ResponseAction string            `json:"response_action,omitempty"`
	Errors         map[string]string `json:"errors,omitempty"`
}

// ViewErrors builds the field-error response. blockID must name a real input block
// of the view, or Slack rejects the response.
func ViewErrors(blockID, message string) ViewResponse {
	return ViewResponse{ResponseAction: "errors", Errors: map[string]string{blockID: message}}
}

// isEmpty reports whether the response closes the modal.
func (r ViewResponse) isEmpty() bool { return r.ResponseAction == "" && len(r.Errors) == 0 }

// ViewHandler answers a view_submission. HandleViewSubmission runs on the
// submitting user's lane, so it never overlaps another of that user's items.
type ViewHandler interface {
	HandleViewSubmission(ctx context.Context, v ViewSubmission) ViewResponse
}

// ViewRouter routes a submission by callback_id to exactly one registered handler.
// An unregistered callback_id closes the modal (empty response).
type ViewRouter map[string]ViewHandler

// HandleViewSubmission implements ViewHandler.
func (r ViewRouter) HandleViewSubmission(ctx context.Context, v ViewSubmission) ViewResponse {
	if h := r[v.CallbackID]; h != nil {
		return h.HandleViewSubmission(ctx, v)
	}
	return ViewResponse{}
}

// LateRefusalNotifier is an optional ViewHandler capability. The transport calls it when a
// handler returned a non-empty (refusing) response that lost the race with the 2.5 s guard
// ACK, so the field error was dropped and the modal closed with no explanation. lost is the
// dropped response, so a notifier can say why; only definite refusals arrive here, because an
// uncertain outcome returns an empty response and tells the submitter itself.
type LateRefusalNotifier interface {
	NotifyLateRefusal(ctx context.Context, v ViewSubmission, lost ViewResponse)
}

// NotifyLateRefusal implements LateRefusalNotifier by routing on callback_id.
func (r ViewRouter) NotifyLateRefusal(ctx context.Context, v ViewSubmission, lost ViewResponse) {
	if n, ok := r[v.CallbackID].(LateRefusalNotifier); ok {
		n.NotifyLateRefusal(ctx, v, lost)
	}
}

// AfterResponder is an optional ViewHandler capability. The transport calls it from the lane item
// once the submission's ACK has gone out (and also when the handler panicked), so a handler that
// holds a notice for the submitter can send it exactly then: a notice posted before the ACK would
// land over a modal that is still open. offer hands the notice to the process-lifetime worker.
type AfterResponder interface {
	AfterResponse(ctx context.Context, v ViewSubmission, offer NoticeOffer)
}

// AfterResponse implements AfterResponder by routing on callback_id.
func (r ViewRouter) AfterResponse(ctx context.Context, v ViewSubmission, offer NoticeOffer) {
	if a, ok := r[v.CallbackID].(AfterResponder); ok {
		a.AfterResponse(ctx, v, offer)
	}
}

var (
	_ ViewHandler         = ViewRouter(nil)
	_ LateRefusalNotifier = ViewRouter(nil)
	_ AfterResponder      = ViewRouter(nil)
)

// ViewOpener opens a modal against a trigger_id (views.open). It is kept out of
// Poster; *slackPoster implements it.
type ViewOpener interface {
	OpenView(ctx context.Context, triggerID string, view slack.ModalViewRequest) error
}

// EphemeralPoster is the slice of Poster the interactive path needs for its
// ephemeral notices.
type EphemeralPoster interface {
	PostEphemeral(ctx context.Context, channelID, userID, text string) error
}

// Interactive is the InboundHandler the Manager receives when interactivity is
// wired. As an InboundHandler it just delegates to Mux; the dialer type-asserts it
// to reach the rest (view handling, the shared limiter, the opener). A plain
// InboundHandler still works: laned block actions run, and view_submissions are
// ACKed empty.
type Interactive struct {
	// Mux is the block-action fan-out (Linker, Gatekeeper, ChatActions, ...).
	Mux InboundMux
	// Views answers view_submissions; nil ACKs every submission empty.
	Views ViewHandler
	// Opener opens modals for laned handlers (see OpenModal).
	Opener ViewOpener
	// Notices posts the ephemeral busy and open-failure replies.
	Notices EphemeralPoster
	// Limiter is the per-Slack-user flood window shared with the Replier. Laned
	// handlers of module 2/3 draw on it for question actions, modal opens and
	// submissions; the transport applies it to every view_submission and to every
	// live run card press (PRD #4846), before the press is admitted to a lane.
	Limiter *Limiter

	clk *interactiveClock // nil = real clock; tests inject

	// asyncOnce starts, on first use, the process-lifetime worker that posts the notices handlers
	// hold for a person (a verdict or answer whose card edit did not reach Slack). It is not tied
	// to a socket connection: a reconnect must not drop a notice that is waiting for its ACK.
	asyncOnce sync.Once
	async     *noticeWorker
}

// NoticeOffer returns the offer that hands a notice job to the process-lifetime notice worker
// without blocking; it reports false when the worker's queue is full and the job was dropped.
func (i *Interactive) NoticeOffer() NoticeOffer {
	return func(job func(ctx context.Context)) bool {
		i.asyncOnce.Do(func() { i.async = startNoticeWorker(context.Background(), nil) })
		return i.async.offer(notice{run: job})
	}
}

// NewInteractive builds the production Interactive. poster supplies the ephemeral
// notices and, when it also implements ViewOpener (the production poster does),
// the modal opener.
func NewInteractive(mux InboundMux, limiter *Limiter, views ViewHandler, poster Poster) *Interactive {
	i := &Interactive{Mux: mux, Views: views, Limiter: limiter}
	if poster != nil {
		i.Notices = poster
		if o, ok := poster.(ViewOpener); ok {
			i.Opener = o
		}
	}
	return i
}

// HandleBlockAction implements InboundHandler by delegating to Mux.
func (i *Interactive) HandleBlockAction(ctx context.Context, a BlockAction) {
	i.Mux.HandleBlockAction(ctx, a)
}

var _ InboundHandler = (*Interactive)(nil)

// interactiveSource is what dialSocketMode asserts an InboundHandler to, to reach
// the interactive collaborators.
type interactiveSource interface {
	InboundHandler
	interactive() *Interactive
}

func (i *Interactive) interactive() *Interactive { return i }

func (i *Interactive) clock() interactiveClock {
	if i.clk != nil {
		return *i.clk
	}
	return realClock()
}

// OpenModal opens view for the press a within its interactive budget. When the
// trigger is already (nearly) expired it opens nothing and posts the ephemeral
// "That took too long, press again"; when views.open fails it posts "Couldn't open
// the form". It returns the cause either way. Handlers of module 2/3 call it from
// their lane.
func (i *Interactive) OpenModal(ctx context.Context, a BlockAction, view slack.ModalViewRequest) error {
	err := openViewWithin(ctx, i.clock(), i.Opener, a, view)
	if err == nil {
		return nil
	}
	text := openFailedText
	if errors.Is(err, errOpenTooLate) {
		text = openTooLateText
	}
	if i.Notices != nil && a.ChannelID != "" && a.SlackUserID != "" {
		wctx, cancel := writeContext(ctx)
		defer cancel()
		_ = i.Notices.PostEphemeral(wctx, a.ChannelID, a.SlackUserID, text)
	}
	return err
}

// errOpenTooLate means too little of the budget remained to try views.open.
var errOpenTooLate = errors.New("slacksvc: trigger budget exhausted before views.open")

// Deadline is when the press's interactive budget runs out; the zero ReceivedAt
// yields the zero time.
func (a BlockAction) Deadline() time.Time {
	if a.ReceivedAt.IsZero() {
		return time.Time{}
	}
	return a.ReceivedAt.Add(interactiveBudget)
}

// openViewWithin calls views.open under a context that is cancelled at the press's
// deadline (received_at + 2.5 s). With less than minOpenBudget left it opens
// nothing and returns errOpenTooLate: an expired trigger can never open a modal.
func openViewWithin(ctx context.Context, clk interactiveClock, opener ViewOpener, a BlockAction, view slack.ModalViewRequest) error {
	if opener == nil {
		return errors.New("slacksvc: no view opener wired")
	}
	deadline := a.Deadline()
	if deadline.IsZero() {
		deadline = clk.now().Add(interactiveBudget)
	}
	if deadline.Sub(clk.now()) < minOpenBudget {
		return errOpenTooLate
	}
	octx, cancel := clk.withDeadline(ctx, deadline)
	defer cancel()
	return opener.OpenView(octx, a.TriggerID, view)
}

// writeContext returns the context a handler uses for its Slack/DB WRITES: it keeps
// ctx's values but not its cancellation or deadline, and is bounded by its own 10 s
// timeout. The request ctx (cancelled at the interactive deadline) is only for
// pre-write reads and views, so a write that has started is never cut off by the 2.5 s
// budget, and a submission whose ACK already went out still completes its write.
func writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
}

// interactiveClock is the injectable time source for the interactive path.
type interactiveClock struct {
	now          func() time.Time
	afterFunc    func(d time.Duration, f func()) (stop func() bool)
	withDeadline func(parent context.Context, t time.Time) (context.Context, context.CancelFunc)
}

func realClock() interactiveClock {
	return interactiveClock{
		now: time.Now,
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
		withDeadline: context.WithDeadline,
	}
}

// acker is the one method of *socketmode.Client the interactive path needs, so
// tests use a fake.
type acker interface {
	Ack(req socketmode.Request, payload ...interface{}) error
}

// socketAcker adapts the managed client to acker with a bounded write: the client's
// own Ack has no deadline and would block a lane worker forever on a dead link.
type socketAcker struct {
	sm  *socketmode.Client
	ctx context.Context
}

func (s socketAcker) Ack(req socketmode.Request, payload ...interface{}) error {
	var pld interface{}
	if len(payload) > 0 {
		pld = payload[0]
	}
	ctx, cancel := context.WithTimeout(s.ctx, ackTimeout)
	defer cancel()
	return s.sm.AckCtx(ctx, req.EnvelopeID, pld)
}

// ackReq ACKs req unless it carries no envelope id (see ackable: acking an empty id
// is protocol garbage). Failures are logged, never fatal.
func ackReq(a acker, req socketmode.Request, payload ...interface{}) {
	if req.EnvelopeID == "" {
		return
	}
	if err := a.Ack(req, payload...); err != nil {
		slog.Warn("slacksvc: socket mode ack failed", "error", Redact(err.Error()))
	}
}

// ackOnce guarantees a view_submission is ACKed exactly once, whichever of the
// lane worker, the 2.5 s guard timer or the inline refusal gets there first.
type ackOnce struct {
	once sync.Once
	ack  acker
	req  socketmode.Request

	mu   sync.Mutex
	stop func() bool // the guard timer's Stop, once armed
}

// setStop records the guard timer's Stop; the next send stops the timer.
func (o *ackOnce) setStop(stop func() bool) {
	o.mu.Lock()
	o.stop = stop
	o.mu.Unlock()
}

// maxAckBytes is just under the 20480-byte limit slack-go's SendCtx enforces on a
// whole Socket Mode response; a larger one is refused and the envelope never ACKed.
const maxAckBytes = 20000

// send ACKs with resp (an empty response ACKs with no payload, which closes the
// modal). A response that would not fit the envelope limit, or an errors response
// with no block to attach to, is replaced by an empty ACK so the envelope is always
// ACKed. It reports whether THIS call performed the ACK; false means another sender
// (the guard timer, the inline refusal) got there first and resp was dropped.
func (o *ackOnce) send(resp ViewResponse) bool {
	delivered := false
	o.once.Do(func() {
		delivered = true
		if !resp.isEmpty() {
			if _, ok := resp.Errors[""]; ok {
				slog.Warn("slacksvc: view response has no block id; ACKing empty")
				resp = ViewResponse{}
			} else if b, err := json.Marshal(socketmode.Response{EnvelopeID: o.req.EnvelopeID, Payload: resp}); err != nil || len(b) >= maxAckBytes {
				slog.Warn("slacksvc: view response too large for an ACK; ACKing empty", "bytes", len(b))
				resp = ViewResponse{}
			}
		}
		if resp.isEmpty() {
			ackReq(o.ack, o.req)
		} else {
			ackReq(o.ack, o.req, resp)
		}
	})
	o.mu.Lock()
	stop := o.stop
	o.mu.Unlock()
	if stop != nil {
		stop()
	}
	return delivered
}

// laneSet is the bounded set of per-Slack-user serial lanes. An entry exists in
// lanes exactly while that user's worker goroutine is active, so len(lanes) is the
// number of active lanes; the value is the user's queue of not-yet-started items.
type laneSet struct {
	ctx    context.Context
	cancel context.CancelFunc
	// inflight counts this set's running lane goroutines. It is interactiveInflight in
	// production, so a lane outlives its connection's stop but not the process: Manager.Run
	// drains it before returning, and the server joins Manager.Run before closing the pool.
	inflight *sync.WaitGroup

	mu    sync.Mutex
	lanes map[string][]func()
}

// interactiveInflight counts every started lane goroutine in the process. A reconnect does
// not wait on it (queued items are dropped and running ones finish on their own); only the
// process-exit drain in Manager.Run does.
var interactiveInflight sync.WaitGroup

// interactiveDrainBudget bounds the process-exit wait for started lane handlers: each write
// a handler makes is bounded by writeTimeout.
const interactiveDrainBudget = writeTimeout

func newLaneSet(parent context.Context) *laneSet {
	ctx, cancel := context.WithCancel(parent)
	return &laneSet{ctx: ctx, cancel: cancel, inflight: &interactiveInflight, lanes: make(map[string][]func())}
}

// drainInflight waits up to budget for wg to reach zero and reports whether it did.
func drainInflight(wg *sync.WaitGroup, budget time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

type admission int

const (
	admitted    admission = iota
	laneFull              // this user's queue holds laneDepth items
	lanesBusy             // maxActiveLanes other users are active
	laneNotIdle           // submissions only: this user's lane has something running or queued
	laneClosed            // the lane set was stopped (socket exit)
)

// enqueue queues item on user's lane, starting the lane when it has none.
func (s *laneSet) enqueue(user string, item func()) admission {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return laneClosed
	}
	if q, active := s.lanes[user]; active {
		if len(q) >= laneDepth {
			return laneFull
		}
		s.lanes[user] = append(q, item)
		return admitted
	}
	if len(s.lanes) >= maxActiveLanes {
		return lanesBusy
	}
	s.lanes[user] = nil
	s.inflight.Add(1)
	go s.work(user, item)
	return admitted
}

// enqueueIdle starts item on user's lane only when the lane is idle (nothing
// running, nothing queued) and a lane slot is free. It never queues.
func (s *laneSet) enqueueIdle(user string, item func()) admission {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return laneClosed
	}
	if _, active := s.lanes[user]; active {
		return laneNotIdle
	}
	if len(s.lanes) >= maxActiveLanes {
		return lanesBusy
	}
	s.lanes[user] = nil
	s.inflight.Add(1)
	go s.work(user, item)
	return admitted
}

// work runs one lane: its first item, then its queue in FIFO order, then retires
// the lane. After stop it drops whatever is still queued; the item already running
// finishes.
func (s *laneSet) work(user string, item func()) {
	defer s.inflight.Done()
	for {
		runLaneItem(item)
		s.mu.Lock()
		q := s.lanes[user]
		if s.ctx.Err() != nil || len(q) == 0 {
			delete(s.lanes, user)
			s.mu.Unlock()
			return
		}
		item = q[0]
		s.lanes[user] = q[1:]
		s.mu.Unlock()
	}
}

func runLaneItem(item func()) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("slacksvc: laned interactive handler panicked", "panic", Redact(fmt.Sprint(r)))
		}
	}()
	item()
}

// stop ends admission and drops queued, unstarted items; running items finish (and the
// process-exit drain in Manager.Run waits for them, bounded).
func (s *laneSet) stop() { s.cancel() }

// notice is one ephemeral to post, or a job to run on the worker (run, which posts its own
// message after re-verifying the person: see postVerifiedNotice).
type notice struct {
	channelID, userID, text string
	run                     func(ctx context.Context)
}

// noticeWorker posts busy notices off the receive loop: a bounded queue and one
// goroutine; offer never blocks and drops when the queue is full.
type noticeWorker struct {
	ch     chan notice
	poster EphemeralPoster
}

func startNoticeWorker(ctx context.Context, poster EphemeralPoster) *noticeWorker {
	w := &noticeWorker{ch: make(chan notice, noticeQueueDepth), poster: poster}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case n := <-w.ch:
				wctx, cancel := writeContext(ctx)
				w.deliver(wctx, n)
				cancel()
			}
		}
	}()
	return w
}

// deliver posts or runs one notice. A panicking job is logged and never ends the worker.
func (w *noticeWorker) deliver(ctx context.Context, n notice) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("slacksvc: notice job panicked", "panic", Redact(fmt.Sprint(r)))
		}
	}()
	if n.run != nil {
		n.run(ctx)
		return
	}
	if w.poster != nil {
		_ = w.poster.PostEphemeral(ctx, n.channelID, n.userID, n.text)
	}
}

// offer queues n without blocking; it reports false when the notice was dropped.
func (w *noticeWorker) offer(n notice) bool {
	if w == nil || (n.run == nil && (n.channelID == "" || n.userID == "")) {
		return false
	}
	select {
	case w.ch <- n:
		return true
	default:
		return false
	}
}

// interactiveDeps is everything handleInteractive needs, built once per socket
// connection by newInteractiveDeps.
type interactiveDeps struct {
	inbound InboundHandler
	views   ViewHandler
	limiter *Limiter
	lanes   *laneSet
	notices *noticeWorker
	clock   interactiveClock
	// async hands handler-held notices to the process-lifetime worker; nil without an *Interactive.
	async NoticeOffer
}

// newInteractiveDeps resolves the interactive collaborators from inbound and starts
// the lane set and the notice worker, both bound to ctx. The returned stop is the
// socket-exit hook: it cancels the lane set (dropping queued items). When inbound is
// a plain InboundHandler (not an *Interactive) it logs one warning: laned block
// actions still run, view_submissions are ACKed empty, and no busy notice is posted.
func newInteractiveDeps(ctx context.Context, inbound InboundHandler) (*interactiveDeps, func()) {
	d := &interactiveDeps{inbound: inbound, clock: realClock(), lanes: newLaneSet(ctx)}
	if src, ok := inbound.(interactiveSource); ok && src.interactive() != nil {
		i := src.interactive()
		d.views = i.Views
		d.limiter = i.Limiter
		d.clock = i.clock()
		d.async = i.NoticeOffer()
		if i.Notices != nil {
			d.notices = startNoticeWorker(ctx, i.Notices)
		}
	} else if inbound != nil {
		slog.Warn("slacksvc: inbound handler is not an *Interactive; modal submissions will be ACKed empty and busy notices are off")
	}
	return d, d.lanes.stop
}

// handleInteractive is the pure seam the receive loop delegates every interactive
// envelope to. It stamps received_at, ACKs, and routes (see the file comment). It
// never blocks on a handler: laned work runs on a lane, and the only inline work is
// the non-laned block actions (today's behavior) and the refusal paths.
//
// ACK discipline: every envelope is ACKed once, immediately, EXCEPT a view_submission,
// whose single ACK is its payload. That ACK comes from exactly one of: the lane
// worker (ViewResponse), the guard timer at received_at+2.5 s (empty), or the inline
// refusal (busy / over the flood limit).
func handleInteractive(ctx context.Context, ack acker, d *interactiveDeps, req socketmode.Request, cb slack.InteractionCallback) {
	receivedAt := d.clock.now()

	switch cb.Type {
	case slack.InteractionTypeBlockActions:
		ackReq(ack, req) // before any work, so Slack does not retry the envelope
		handleBlockActions(ctx, d, cb, receivedAt)

	case slack.InteractionTypeViewSubmission:
		handleViewSubmission(ctx, ack, d, req, cb, receivedAt)

	default: // view_closed and anything unrecognised: ACK and ignore
		ackReq(ack, req)
	}
}

// handleBlockActions splits the callback per action: laned ids go to the user's
// lane; the rest run inline through routeInteractive exactly as before.
func handleBlockActions(ctx context.Context, d *interactiveDeps, cb slack.InteractionCallback, receivedAt time.Time) {
	if d.inbound == nil {
		return
	}
	var inline []*slack.BlockAction
	for _, ba := range cb.ActionCallback.BlockActions {
		if ba == nil {
			continue
		}
		if !isLanedAction(ba.ActionID) {
			inline = append(inline, ba)
			continue
		}
		a := blockActionFrom(cb, ba)
		a.ReceivedAt = receivedAt
		// A card press draws on the shared per-user flood window HERE, before it can take a lane
		// slot: over the window it is dropped with no busy notice and no handler call. CardActions
		// itself never calls the limiter, so one press is counted exactly once. (The question
		// buttons count inside their handler; gate verdict buttons are not limited.)
		if isCardAction(ba.ActionID) && d.limiter != nil && !d.limiter.Allow(a.SlackUserID) {
			continue
		}
		item := func() {
			hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), laneHandlerTimeout)
			defer cancel()
			d.inbound.HandleBlockAction(hctx, a)
		}
		if res := d.lanes.enqueue(a.SlackUserID, item); res != admitted && res != laneClosed {
			d.notices.offer(notice{channelID: a.ChannelID, userID: a.SlackUserID, text: busyText})
		}
	}
	if len(inline) > 0 {
		rest := cb
		rest.ActionCallback.BlockActions = inline
		routeInteractive(ctx, d.inbound, rest)
	}
}

// handleViewSubmission admits, refuses or short-circuits one submission. The caller
// has NOT ACKed it; this function guarantees exactly one ACK.
func handleViewSubmission(ctx context.Context, ack acker, d *interactiveDeps, req socketmode.Request, cb slack.InteractionCallback, receivedAt time.Time) {
	sub := viewSubmissionFrom(cb, receivedAt)
	once := &ackOnce{ack: ack, req: req}

	// Nothing to answer it: close the modal.
	if d.views == nil || d.inbound == nil {
		once.send(ViewResponse{})
		return
	}
	// The shared flood limiter runs first for every submission.
	if d.limiter != nil && !d.limiter.Allow(sub.SlackUserID) {
		once.send(ViewErrors(busyBlockID(sub), tooManyText))
		return
	}

	// Guard: whatever happens to the lane, the envelope is ACKed (empty) at
	// received_at + 2.5 s. The worker's ACK stops it.
	guardAfter := max(sub.Deadline().Sub(d.clock.now()), 0)
	once.setStop(d.clock.afterFunc(guardAfter, func() { once.send(ViewResponse{}) }))

	item := func() {
		// Only views.open and the ACK are bound to the trigger's 2.5 s window (owner decision
		// A1), so the handler carries no such deadline: it outlives the socket (handlers finish
		// on their own context), is bounded by laneHandlerTimeout so a hung dependency cannot
		// pin a lane, and writes through writeContext.
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), laneHandlerTimeout)
		defer cancel()
		resp := d.views.HandleViewSubmission(hctx, sub)
		// A non-empty response that lost to the guard is a refusal the submitter will never
		// see (the modal already closed): let the handler tell them another way. The notice
		// gets a fresh context, since hctx is at or past its deadline.
		if !once.send(resp) && !resp.isEmpty() {
			if n, ok := d.views.(LateRefusalNotifier); ok {
				nctx, cancel := writeContext(ctx)
				defer cancel()
				n.NotifyLateRefusal(nctx, sub, resp)
			}
		}
	}
	wrapped := wrapSubmission(item, once)
	laneItem := func() {
		// Registered before anything runs, so it runs last: after the ACK attempt (the handler's
		// own send, or wrapSubmission's; a failed ACK write still gets its notice, the verdict landed) and also when the handler panicked and runLaneItem recovers.
		defer func() {
			if ar, ok := d.views.(AfterResponder); ok {
				actx, cancel := writeContext(ctx)
				defer cancel()
				ar.AfterResponse(actx, sub, d.async)
			}
		}()
		wrapped()
	}
	switch d.lanes.enqueueIdle(sub.SlackUserID, laneItem) {
	case admitted:
	case laneClosed:
		// Socket exit: best effort; the guard still ACKs.
	default:
		// The lane is busy (or all lane slots are): refuse inline, never queue.
		once.send(ViewErrors(busyBlockID(sub), busyText))
	}
}

// wrapSubmission makes a panic in the view handler still ACK (empty) instead of
// leaving the envelope to the guard.
func wrapSubmission(item func(), once *ackOnce) func() {
	return func() {
		defer once.send(ViewResponse{}) // no-op when the handler already ACKed
		item()
	}
}

// blockActionFrom builds the BlockAction for one pressed button. The actor is ALWAYS
// the Slack-authenticated envelope user, never a value read from the payload.
func blockActionFrom(cb slack.InteractionCallback, ba *slack.BlockAction) BlockAction {
	return BlockAction{
		SlackUserID: cb.User.ID,
		ActionID:    ba.ActionID,
		Value:       ba.Value,
		ChannelID:   cb.Container.ChannelID,
		MessageTS:   cb.Container.MessageTs,
		TriggerID:   cb.TriggerID,
	}
}

func viewSubmissionFrom(cb slack.InteractionCallback, receivedAt time.Time) ViewSubmission {
	var values map[string]map[string]slack.BlockAction
	if cb.View.State != nil {
		values = cb.View.State.Values
	}
	return ViewSubmission{
		SlackUserID:     cb.User.ID,
		CallbackID:      cb.View.CallbackID,
		ViewID:          cb.View.ID,
		ViewHash:        cb.View.Hash,
		PrivateMetadata: cb.View.PrivateMetadata,
		Values:          values,
		ReceivedAt:      receivedAt,
	}
}

// busyBlockID names the input block a "busy" field error attaches to: it must be a
// real block of the view, or Slack rejects the response. Answer modal: the first
// question's choice block when the view has one, else its text block; revise:
// feedback; reject: reason; anything else: the smallest block id in the state.
func busyBlockID(v ViewSubmission) string {
	switch v.CallbackID {
	case callbackAnswer:
		if _, ok := v.Values[blockAnswerPick]; ok {
			return blockAnswerPick
		}
		return blockAnswerText
	case callbackRevise:
		return blockReviseInput
	case callbackReject:
		return blockRejectInput
	}
	ids := make([]string, 0, len(v.Values))
	for id := range v.Values {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}

// ViewMetadata is the private_metadata a modal carries: a ROUTING HINT only. A
// submission re-resolves the actor, reads the run owner-scoped and compares this with
// the live anchor and run state before any effect. Keys are short to stay inside the
// 512-byte cap Slack-side limits and our own bound allow.
type ViewMetadata struct {
	V          int    `json:"v"`
	Kind       string `json:"kind"`
	RunID      string `json:"run_id"`
	ChannelID  string `json:"channel_id"`
	MessageTS  string `json:"message_ts"`
	RootTS     string `json:"root_ts,omitempty"`
	QuestionID string `json:"question_id,omitempty"`
	// QuestionDigest is questionPayloadDigest of the payload an Answer modal was rendered from.
	QuestionDigest string `json:"qd,omitempty"`
	GateTS         string `json:"gate_ts,omitempty"`
	GateRevision   *int64 `json:"gate_revision,omitempty"`
}

// ErrViewMetadata is returned by EncodeViewMetadata / DecodeViewMetadata for
// anything oversized, unparsable or of an unknown version.
var ErrViewMetadata = errors.New("slacksvc: invalid view private_metadata")

// EncodeViewMetadata serialises m (always as v1) and refuses more than 512 bytes.
func EncodeViewMetadata(m ViewMetadata) (string, error) {
	m.V = viewMetadataVersion
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrViewMetadata, err)
	}
	if len(b) > maxViewMetadataBytes {
		return "", fmt.Errorf("%w: %d bytes exceeds %d", ErrViewMetadata, len(b), maxViewMetadataBytes)
	}
	return string(b), nil
}

// DecodeViewMetadata parses private_metadata, refusing more than 512 bytes,
// unparsable input and any version other than 1.
func DecodeViewMetadata(s string) (ViewMetadata, error) {
	var m ViewMetadata
	if len(s) > maxViewMetadataBytes {
		return m, fmt.Errorf("%w: %d bytes exceeds %d", ErrViewMetadata, len(s), maxViewMetadataBytes)
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return ViewMetadata{}, fmt.Errorf("%w: %v", ErrViewMetadata, err)
	}
	if m.V != viewMetadataVersion {
		return ViewMetadata{}, fmt.Errorf("%w: unsupported version %d", ErrViewMetadata, m.V)
	}
	return m, nil
}
