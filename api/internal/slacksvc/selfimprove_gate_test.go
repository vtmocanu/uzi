package slacksvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The self_improve gate DM: a scheduled self_improve run parked at awaiting_approval is a real human
// gate with no card, so its owner gets one standalone DM (selfimprove_gate.go). Every test runs with
// the live cards ON and no anchor, and drives handle, attemptDecision, handleFlush or
// handleDecisionRetry directly, never PublishState.

// msgReadCounter counts the anchor reads the notifier makes: the gate DM has no anchor, so a
// deferred attempt must never read one.
type msgReadCounter struct {
	NotifierStore
	reads int
}

func (c *msgReadCounter) GetSlackRunMessage(ctx context.Context, id uuid.UUID) (store.SlackRunMessage, error) {
	c.reads++
	return c.NotifierStore.GetSlackRunMessage(ctx, id)
}

type siEnv struct {
	*schedEnv
	msgs *msgReadCounter
}

const siGateTitle = "Self-improvement run waiting for plan approval"

func newSIEnv(t *testing.T, decisions bool, now time.Time) *siEnv {
	t.Helper()
	e := &siEnv{schedEnv: newSchedEnv(t, schedOpts{row: quietContext(decisions), now: now})}
	if !e.n.cardActive() {
		t.Fatal("the live cards must be on")
	}
	e.ls.row = nil // no anchor
	e.msgs = &msgReadCounter{NotifierStore: e.n.store}
	e.n.store = e.msgs
	e.rc.Kind = runkind.SelfImprove
	return e
}

// gateAt stages a self_improve plan gate at revision rev.
func (e *siEnv) gateAt(rev int64) {
	e.gate(rev)
	e.rc.Kind = runkind.SelfImprove
	e.ls.crossCheckRun.Kind = runkind.SelfImprove
}

func (e *siEnv) dms() []schedReq { return e.sp.requests("blocks") }

func (e *siEnv) dmFails() {
	e.sp.blocksErr = func(c blockCall) error {
		if strings.Contains(c.sectionText, "waiting for plan approval") {
			return errors.New("channel_not_found")
		}
		return nil
	}
}

func (e *siEnv) gateKey(rev int64) string { return keyGate(e.id, rev) }

func (e *siEnv) retryEvent(it *fsItem) schedEvent {
	row := store.ClaimPendingSlackDecisionsRow{
		ID: it.id, UserID: parityUser, RunID: pgtype.UUID{Bytes: e.id, Valid: true},
		ItemKey: it.key, WindowEnd: tstzOrNull(quietWindowEnd), CreatedAt: tstzOrNull(quietInside),
	}
	return schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}}
}

func (e *siEnv) noCard() {
	e.t.Helper()
	if e.ls.row != nil || len(e.ls.upserted) != 0 {
		e.t.Fatalf("a self_improve gate DM creates no root or card: row %+v, inserts %+v", e.ls.row, e.ls.upserted)
	}
	e.n.cards.mu.Lock()
	marks := len(e.n.cards.dirty)
	e.n.cards.mu.Unlock()
	if marks != 0 {
		e.t.Fatalf("a self_improve gate DM marks no card: %d marks", marks)
	}
}

func TestSelfImproveGateBlocksAreFixedContent(t *testing.T) {
	id := uuid.MustParse("00000000-0000-4000-8000-0000000000aa")
	blocks, fallback := selfImproveGateBlocks("https://uzi.example", id)
	_, text := blockSummary(blocks)
	if text != "⏸️ *"+siGateTitle+"*\n<https://uzi.example/runs/"+id.String()+"|Open in uzi>" {
		t.Fatalf("text = %q", text)
	}
	if fallback != siGateTitle+" https://uzi.example/runs/"+id.String() {
		t.Fatalf("fallback = %q", fallback)
	}
	blocks, fallback = selfImproveGateBlocks("", id)
	_, text = blockSummary(blocks)
	if text != "⏸️ *"+siGateTitle+"*" || fallback != siGateTitle {
		t.Fatalf("without a base URL: text %q, fallback %q", text, fallback)
	}
}

// T1: one DM per gate, with fixed content, to the owner's DM and no thread.
func TestSelfImproveGateEventPostsOneStandaloneDM(t *testing.T) {
	e := newSIEnv(t, true, quietMidday)
	e.gateAt(1)
	e.fire("awaiting_approval")

	reqs := e.dms()
	if len(reqs) != 1 {
		t.Fatalf("posts = %+v, want exactly one DM", e.sp.requests(""))
	}
	r := reqs[0]
	runURL := "https://uzi.example/runs/" + e.id.String()
	if r.channel != "D1" || r.thread != "" {
		t.Fatalf("the DM is a standalone post to the owner's DM: %+v", r)
	}
	if !strings.Contains(r.fallback, "waiting for plan approval") || !strings.Contains(r.fallback, runURL) {
		t.Fatalf("fallback = %q", r.fallback)
	}
	if !strings.Contains(r.text, "waiting for plan approval") || !strings.Contains(r.text, runURL) {
		t.Fatalf("text = %q", r.text)
	}
	for _, leak := range []string{"acme", "Parity", "Classify retryable", "4900"} {
		if strings.Contains(r.text, leak) || strings.Contains(r.fallback, leak) {
			t.Fatalf("the DM must not carry %q: %+v", leak, r)
		}
	}
	e.noCard()
	if e.fs.callCount("DeferSlackItem") != 0 {
		t.Fatalf("outside a window nothing is deferred: %v", e.fs.calls)
	}

	e.fire("awaiting_approval") // a duplicate event for the same gate
	if len(e.dms()) != 1 {
		t.Fatalf("one DM per gate: %d posts", len(e.dms()))
	}

	e.gateAt(2) // a re-plan: a new gate revision is a new gate
	e.fire("awaiting_approval")
	if len(e.dms()) != 2 {
		t.Fatalf("a new gate revision gets its own DM: %d posts", len(e.dms()))
	}
	e.noCard()
}

// T1b: an event that is not awaiting_approval acts on nothing, whatever the stored state says.
func TestSelfImproveGateIgnoresAnEventThatIsNotAwaitingApproval(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if len(e.sp.requests("")) != 0 || e.fs.callCount("DeferSlackItem") != 0 {
		t.Fatalf("posts %+v, calls %v", e.sp.requests(""), e.fs.calls)
	}
}

// T2: inside an opted-in window the gate is deferred as a decision row, and delivered after it
// without an anchor.
func TestSelfImproveGateDefersInQuietWindowAndDeliversAfter(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	if len(e.sp.requests("")) != 0 {
		t.Fatalf("nothing may be posted inside the window: %+v", e.sp.requests(""))
	}
	it := e.fs.item(e.gateKey(1))
	if it == nil || it.class != "decision" || it.decisionState != "pending" || it.consumed || e.fs.callCount("DeferSlackItem") != 1 {
		t.Fatalf("one pending decision row: %+v, calls %v", it, e.fs.calls)
	}
	e.fire("awaiting_approval") // a repeated event is a no-op
	if e.fs.callCount("DeferSlackItem") != 1 || len(e.fs.items) != 1 {
		t.Fatalf("a repeated event writes nothing: %v", e.fs.calls)
	}

	e.afterWindow()
	e.tick()
	if len(e.dms()) != 1 || e.dms()[0].channel != "D1" || e.dms()[0].thread != "" || !e.dms()[0].paced {
		t.Fatalf("one paced DM after the window: %+v", e.sp.requests(""))
	}
	if e.msgs.reads != 0 {
		t.Fatalf("no anchor is read: %d reads", e.msgs.reads)
	}
	e.noCard()
	if e.fs.callCount("MarkSlackDecisionAnchored") != 0 || e.fs.callCount("MarkSlackDecisionStale") != 1 {
		t.Fatalf("a delivered row is settled stale, never anchored: %v", e.fs.calls)
	}
	if it.decisionState != "stale" || !it.consumed {
		t.Fatalf("the row must be consumed: %+v", it)
	}
	if rows, _ := e.fs.ClaimPendingSlackDecisions(context.Background(), 10); len(rows) != 0 {
		t.Fatalf("a consumed row is no longer selected: %+v", rows)
	}
	e.fire("awaiting_approval")
	if len(e.dms()) != 1 {
		t.Fatalf("no second DM for a delivered gate: %d", len(e.dms()))
	}
}

// T2b: a deferred gate whose run no longer awaits that exact gate is retired, never posted.
func TestSelfImproveGateRetiresAStaleRow(t *testing.T) {
	for name, stale := range map[string]func(e *siEnv){
		"context row not awaiting": func(e *siEnv) { e.rc.Status = "running" },
		"context row at rev 2":     func(e *siEnv) { e.rc.GateRevision = 2 },
		"context row not a self_improve run": func(e *siEnv) {
			e.rc.Kind = "issue"
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSIEnv(t, true, quietInside)
			e.gateAt(1)
			e.fire("awaiting_approval")
			stale(e)
			e.afterWindow()
			e.tick()
			if len(e.dms()) != 0 {
				t.Fatalf("no DM for a gate that is gone: %+v", e.sp.requests(""))
			}
			it := e.fs.item(e.gateKey(1))
			if it.decisionState != "stale" || !it.consumed {
				t.Fatalf("the row must be retired: %+v", it)
			}
			if e.fs.callCount("RecordSlackDeferredFailure") != 0 {
				t.Fatal("a retired gate is not a failed post")
			}
		})
	}
}

// T2c: a window that reopens while the attempt is in flight defers the DM again and records no
// failure.
func TestSelfImproveGateWindowReopensMidAttempt(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	e.afterWindow()
	next := quietInside.Add(24 * time.Hour)
	e.ls.rcHook = func(context.Context, uuid.UUID) (store.GetSlackRunContextRow, error) {
		e.ls.rcHook = nil
		e.setNow(next) // the next window opens while the context is read
		return *e.rc, nil
	}
	e.tick()
	it := e.fs.item(e.gateKey(1))
	if len(e.dms()) != 0 {
		t.Fatalf("no post inside the reopened window: %+v", e.sp.requests(""))
	}
	if it.decisionState != "pending" || it.consumed || it.attempts != 0 || !it.lastFailed.IsZero() {
		t.Fatalf("the row stays pending with no failure: %+v", it)
	}

	e.setNow(next.Add(9 * time.Hour)) // after window 2
	e.tick()
	if len(e.dms()) != 1 || it.decisionState != "stale" || !it.consumed {
		t.Fatalf("after the window one DM: %+v, row %+v", e.sp.requests(""), it)
	}
}

// T2d: a failed post records a failure and the retry pass honours the backoff.
func TestSelfImproveGateRetryHonoursBackoff(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	e.afterWindow()
	it := e.fs.item(e.gateKey(1))
	retry := e.retryEvent(it)

	e.dmFails()
	e.n.handleScheduled(context.Background(), retry)
	if len(e.dms()) != 1 || e.fs.callCount("RecordSlackDeferredFailure") != 1 {
		t.Fatalf("one failed post, one failure: %+v, calls %v", e.sp.requests(""), e.fs.calls)
	}
	if it.decisionState != "pending" || it.consumed || it.attempts != 1 || it.lastFailed.IsZero() {
		t.Fatalf("the row stays pending with the failure: %+v", it)
	}

	e.sp.blocksErr = nil
	e.n.handleScheduled(context.Background(), retry) // selected before the failure
	if len(e.dms()) != 1 {
		t.Fatalf("a retry inside the backoff posts nothing: %d", len(e.dms()))
	}
	e.clock.advance(2 * time.Minute)
	e.n.handleScheduled(context.Background(), retry)
	if len(e.dms()) != 2 || it.decisionState != "stale" || !it.consumed {
		t.Fatalf("after the backoff one DM and the row consumed: %+v, row %+v", e.sp.requests(""), it)
	}
	if e.msgs.reads != 0 {
		t.Fatalf("no anchor is read: %d", e.msgs.reads)
	}
}

// T2e: a Retry-After between readiness and the post makes no request, gives the stamp back and
// records no failure.
func TestSelfImproveGateRetryAfterBetweenReadinessAndPost(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	e.afterWindow()
	it := e.fs.item(e.gateKey(1))
	e.fs.hooks["SetSlackDecisionAttempted"] = func() {
		delete(e.fs.hooks, "SetSlackDecisionAttempted")
		e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
	}
	ctx := context.Background()
	res := e.n.attemptDecision(ctx, decisionRef{id: it.id, user: parityUser, run: it.run, key: it.key}, "D1", e.n.viewFor(ctx, parityUser))
	if res.kind != attemptRefused || res.at.Before(e.clock.now().Add(scheduledChannelGap)) {
		t.Fatalf("result = %+v, want a refusal not before now+gap", res)
	}
	if len(e.sp.requests("")) != 0 {
		t.Fatalf("no request under the hold: %+v", e.sp.requests(""))
	}
	if !it.attemptedAt.IsZero() || it.attempts != 0 || !it.lastFailed.IsZero() || it.decisionState != "pending" {
		t.Fatalf("the stamp is given back and no failure recorded: %+v", it)
	}
	if e.fs.callCount("RestoreSlackDecisionAttempted") != 1 || e.fs.callCount("RecordSlackDeferredFailure") != 0 {
		t.Fatalf("calls = %v", e.fs.calls)
	}

	e.clock.advance(31 * time.Second)
	e.tick()
	if len(e.dms()) != 1 || it.decisionState != "stale" || !it.consumed {
		t.Fatalf("after the hold one DM: %+v, row %+v", e.sp.requests(""), it)
	}
}

// T2f: a DM Slack accepted whose row could not be settled is never sent twice.
func TestSelfImproveGateSettleFailureDoesNotResend(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	e.afterWindow()
	it := e.fs.item(e.gateKey(1))
	e.fs.errs["MarkSlackDecisionStale"] = errors.New("database is down")
	e.tick()
	if len(e.dms()) != 1 || it.decisionState != "pending" || it.consumed {
		t.Fatalf("the DM is out and the row is still pending: %+v, row %+v", e.sp.requests(""), it)
	}
	if e.fs.callCount("RecordSlackDeferredFailure") != 0 {
		t.Fatal("a delivered DM is not a failure")
	}
	// The same flush's summary still lists the unsettled gate, as waiting (no failure was recorded).
	lines := e.lines()
	e.wantLine(lines, 0, "Plan ready", "waiting")
	if strings.Contains(lines[0], "posting failed") {
		t.Fatalf("a delivered DM is not listed as a failed post: %q", lines[0])
	}

	delete(e.fs.errs, "MarkSlackDecisionStale")
	e.clock.advance(2 * time.Minute)
	e.tick()
	if len(e.dms()) != 1 {
		t.Fatalf("no second DM: %+v", e.sp.requests(""))
	}
	if it.decisionState != "stale" || !it.consumed {
		t.Fatalf("the next pass retires the row: %+v", it)
	}
}

// T2g: a failed deferred post, the summary line it leaves, a duplicate event during the backoff, the
// retry that delivers and a later summary that no longer lists it.
func TestSelfImproveGateFailedPostThenRetryDelivers(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	it := e.fs.item(e.gateKey(1))
	if it == nil || len(e.sp.requests("")) != 0 {
		t.Fatalf("window 1 defers the gate: %+v", it)
	}

	e.afterWindow()
	e.dmFails()
	e.tick()
	if len(e.dms()) != 1 || it.decisionState != "pending" || it.attempts != 1 || it.lastFailed.IsZero() {
		t.Fatalf("the flush attempt failed and left the row pending: %+v, row %+v", e.sp.requests(""), it)
	}
	lines := e.lines()
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	e.wantLine(lines, 0, "Plan ready", "waiting, posting failed")

	e.sp.blocksErr = nil
	e.fire("awaiting_approval") // a duplicate event outside any window, before the next retry
	if len(e.dms()) != 1 {
		t.Fatalf("the live row belongs to the scheduler: %+v", e.sp.requests(""))
	}

	e.clock.advance(2 * time.Minute)
	e.tick()
	if len(e.dms()) != 2 || it.decisionState != "stale" || !it.consumed {
		t.Fatalf("the retry delivers once: %+v, row %+v", e.sp.requests(""), it)
	}

	// Window 2: a later summary does not list the delivered gate.
	e.setNow(quietInside.Add(24 * time.Hour))
	e.fs.add(parityUser, uuid.Nil, "automation", keyNotification(uuid.New()), "schedule_error", quietWindowEnd.Add(24*time.Hour))
	e.setNow(quietAfter.Add(24 * time.Hour))
	e.tick()
	sums := e.summaries()
	if len(sums) != 2 {
		t.Fatalf("summaries = %d, want 2", len(sums))
	}
	if strings.Contains(sums[1].text, "Plan ready") || !strings.Contains(sums[1].text, "Schedule error") {
		t.Fatalf("the second summary lists only the notification: %q", sums[1].text)
	}
	if len(e.dms()) != 2 {
		t.Fatalf("no further DM: %d", len(e.dms()))
	}
}

// T2h: outside a window the deferral row decides whether the event may act.
func TestSelfImproveGateRowLookupDecidesTheEvent(t *testing.T) {
	t.Run("a lookup error holds the event", func(t *testing.T) {
		e := newSIEnv(t, true, quietMidday)
		e.gateAt(1)
		e.fs.errs["GetSlackDeferredItemByKey"] = errors.New("database is down")
		e.fire("awaiting_approval")
		if len(e.sp.requests("")) != 0 || e.fs.callCount("DeferSlackItem") != 0 {
			t.Fatalf("no DM and no deferral: %+v, calls %v", e.sp.requests(""), e.fs.calls)
		}
	})
	t.Run("a consumed row does not hold it", func(t *testing.T) {
		e := newSIEnv(t, true, quietMidday)
		e.gateAt(1)
		old := e.fs.add(parityUser, e.id, "decision", e.gateKey(1), "gate", quietWindowEnd)
		old.consumed, old.decisionState = true, "stale"
		e.fire("awaiting_approval")
		if len(e.dms()) != 1 {
			t.Fatalf("a consumed row lets the event post: %+v", e.sp.requests(""))
		}
	})
	t.Run("a live row belongs to the scheduler", func(t *testing.T) {
		e := newSIEnv(t, true, quietMidday)
		e.gateAt(1)
		e.fs.add(parityUser, e.id, "decision", e.gateKey(1), "gate", quietWindowEnd)
		e.fire("awaiting_approval")
		if len(e.sp.requests("")) != 0 {
			t.Fatalf("a pending row is the scheduler's: %+v", e.sp.requests(""))
		}
	})
}

// T3: without the decision opt-in a quiet window never holds the gate.
func TestSelfImproveGatePostsInsideAWindowWithoutTheOptIn(t *testing.T) {
	e := newSIEnv(t, false, quietInside)
	e.gateAt(1)
	e.fire("awaiting_approval")
	if len(e.dms()) != 1 || e.fs.callCount("DeferSlackItem") != 0 {
		t.Fatalf("posts %+v, calls %v", e.sp.requests(""), e.fs.calls)
	}
}

// T4: everything that is not a self_improve gate stays silent.
func TestSelfImproveGateStaysSilentOtherwise(t *testing.T) {
	t.Run("self_improve running and completed", func(t *testing.T) {
		e := newSIEnv(t, true, quietMidday)
		e.gateAt(1)
		e.fire("running")
		e.fire("completed")
		if len(e.sp.requests("")) != 0 {
			t.Fatalf("posts = %+v", e.sp.requests(""))
		}
	})
	t.Run("a judge run at awaiting_approval", func(t *testing.T) {
		e := newSIEnv(t, true, quietMidday)
		e.gateAt(1)
		e.rc.Kind = runkind.Judge
		e.fire("awaiting_approval")
		if len(e.sp.requests("")) != 0 || e.fs.callCount("GetSlackDeferredItemByKey") != 0 {
			t.Fatalf("posts %+v, calls %v", e.sp.requests(""), e.fs.calls)
		}
	})
	t.Run("an undeliverable owner inside an opted-in window", func(t *testing.T) {
		e := newSIEnv(t, true, quietInside)
		e.gateAt(1)
		e.ls.slackID = ""
		e.fire("awaiting_approval")
		if len(e.sp.requests("")) != 0 || e.fs.callCount("DeferSlackItem") != 0 || e.fs.callCount("GetSlackDeferredItemByKey") != 0 {
			t.Fatalf("posts %+v, calls %v", e.sp.requests(""), e.fs.calls)
		}
	})
}

// The gate DM goes through the delivery verifier at send time: an owner who becomes undeliverable
// after the message is built (here, while the base URL is read) gets no DM, and the gate is not
// recorded as delivered.
func TestSelfImproveGateReverifiesTheOwnerAtSendTime(t *testing.T) {
	e := newSIEnv(t, true, quietMidday)
	e.gateAt(1)
	base := e.n.baseURL
	e.n.baseURL = func(ctx context.Context) (string, error) {
		e.ls.slackID = ""
		return base(ctx)
	}
	e.fire("awaiting_approval")
	if len(e.sp.requests("")) != 0 {
		t.Fatalf("posts = %+v", e.sp.requests(""))
	}
	if _, ok := e.n.siGates[e.id]; ok {
		t.Fatal("an undelivered gate was recorded in siGates")
	}
}

// An awaiting_approval event for a run that has since left its gate sends nothing: the reloaded run
// must still be at the gate.
func TestSelfImproveGateIgnoresALateEventForARunThatMovedOn(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(1)
	e.rc.Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
	if len(e.sp.requests("")) != 0 || e.fs.callCount("DeferSlackItem") != 0 || e.fs.callCount("GetSlackDeferredItemByKey") != 0 {
		t.Fatalf("posts %+v, calls %v", e.sp.requests(""), e.fs.calls)
	}
}

// A legacy gate with no allocated revision (gate_revision 0) is never deferred, as on the card path:
// inside an opted-in window it posts at once and writes no row.
func TestSelfImproveGateRevisionZeroIsNeverDeferred(t *testing.T) {
	e := newSIEnv(t, true, quietInside)
	e.gateAt(0)
	e.fire("awaiting_approval")
	if len(e.dms()) != 1 || e.fs.callCount("DeferSlackItem") != 0 || e.fs.callCount("GetSlackDeferredItemByKey") != 0 {
		t.Fatalf("posts %+v, calls %v", e.sp.requests(""), e.fs.calls)
	}
}

// A terminal event forgets the run's delivered gate, so the per-process dedupe tracks only live runs.
func TestSelfImproveGateTerminalEventForgetsTheGate(t *testing.T) {
	e := newSIEnv(t, true, quietMidday)
	e.gateAt(1)
	e.fire("awaiting_approval")
	if _, ok := e.n.siGates[e.id]; !ok || len(e.dms()) != 1 {
		t.Fatalf("the delivered gate is recorded: %v, posts %d", e.n.siGates, len(e.dms()))
	}
	e.fire("completed")
	if _, ok := e.n.siGates[e.id]; ok {
		t.Fatalf("a terminal event forgets the gate: %v", e.n.siGates)
	}
}
