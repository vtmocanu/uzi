package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// methodUnregisteredForTest is a Slack method the budget has no registration for, neither a token
// bucket nor a hold.
const methodUnregisteredForTest = "chat.pinMessage"

type budgetClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *budgetClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *budgetClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestBudget() (*SlackBudget, *budgetClock) {
	c := &budgetClock{t: time.Unix(1_700_000_000, 0)}
	return newSlackBudget(c.now), c
}

// drain consumes decision tokens until the bucket holds exactly left tokens.
func drainTo(t *testing.T, b *SlackBudget, left int) {
	t.Helper()
	for i := 0; i < int(budgetCapacity)-left; i++ {
		if !b.Admit(MethodChatUpdate, PriorityDecision) {
			t.Fatalf("drain denied at %d", i)
		}
	}
}

func TestBudgetCapacityThenDenied(t *testing.T) {
	b, _ := newTestBudget()
	for i := 0; i < 40; i++ {
		if !b.Admit(MethodChatUpdate, PriorityDecision) {
			t.Fatalf("admission %d denied within capacity", i)
		}
	}
	if b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("41st admission must be denied")
	}
}

func TestBudgetRefillsOverTime(t *testing.T) {
	b, c := newTestBudget()
	drainTo(t, b, 0)
	if b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("empty bucket admitted")
	}
	c.advance(1500 * time.Millisecond) // 1 token at 40/min
	if !b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("one token must have refilled after 1.5s")
	}
	if b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("only one token refilled")
	}
	c.advance(time.Hour) // refill is capped at capacity
	n := 0
	for b.Admit(MethodChatUpdate, PriorityDecision) {
		n++
	}
	if n != 40 {
		t.Fatalf("refill must cap at 40, admitted %d", n)
	}
}

func TestBudgetReservesByPriority(t *testing.T) {
	for _, tc := range []struct {
		left                             int
		telemetry, status, terminal, dec bool
	}{
		{10, true, true, true, true},
		{9, false, true, true, true},
		{5, false, true, true, true},
		{4, false, false, true, true},
		{2, false, false, true, true},
		{1, false, false, false, true},
		{0, false, false, false, false},
	} {
		for prio, want := range map[Priority]bool{
			PriorityTelemetry: tc.telemetry, PriorityStatus: tc.status,
			PriorityTerminal: tc.terminal, PriorityDecision: tc.dec,
		} {
			b, _ := newTestBudget()
			drainTo(t, b, tc.left)
			if got := b.Admit(MethodChatUpdate, prio); got != want {
				t.Errorf("tokens=%d prio=%d: admitted=%v want %v", tc.left, prio, got, want)
			}
		}
	}
}

func TestBudgetTelemetryDeniedWhileDecisionAdmitted(t *testing.T) {
	b, _ := newTestBudget()
	drainTo(t, b, 5)
	if b.Admit(MethodChatUpdate, PriorityTelemetry) {
		t.Fatal("telemetry admitted with 5 left")
	}
	if !b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("decision denied with 5 left")
	}
}

func TestBudget429SetsNotBefore(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		wait time.Duration
	}{
		{"rate limited", &slack.RateLimitedError{RetryAfter: 7 * time.Second}, 7 * time.Second},
		{"wrapped rate limited", fmt.Errorf("w: %w", &slack.RateLimitedError{RetryAfter: 7 * time.Second}), 7 * time.Second},
		{"status 429", slack.StatusCodeError{Code: 429, Status: "429 Too Many Requests"}, 30 * time.Second},
		{"status 429 ptr", &slack.StatusCodeError{Code: 429}, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c := newTestBudget()
			b.Observe(MethodChatUpdate, tc.err)
			for _, p := range []Priority{PriorityTelemetry, PriorityStatus, PriorityTerminal, PriorityDecision} {
				if b.Admit(MethodChatUpdate, p) {
					t.Fatalf("prio %d admitted during 429 window", p)
				}
			}
			c.advance(tc.wait - time.Millisecond)
			if b.Admit(MethodChatUpdate, PriorityDecision) {
				t.Fatal("admitted before notBefore")
			}
			c.advance(2 * time.Millisecond)
			if !b.Admit(MethodChatUpdate, PriorityDecision) {
				t.Fatal("denied after notBefore passed")
			}
		})
	}
}

func TestBudgetIgnoresOtherErrorsAndUnknownMethods(t *testing.T) {
	b, _ := newTestBudget()
	b.Observe(MethodChatUpdate, errors.New("boom"))
	b.Observe(MethodChatUpdate, slack.StatusCodeError{Code: 500})
	b.Observe(MethodChatUpdate, nil)
	if !b.Admit(MethodChatUpdate, PriorityDecision) {
		t.Fatal("non-429 errors must not deny")
	}
	if !b.Admit(methodUnregisteredForTest, PriorityTelemetry) {
		t.Fatal("unregistered methods are unbudgeted")
	}
	// An unregistered method records no hold either: its 429 is dropped.
	b.Observe(methodUnregisteredForTest, &slack.RateLimitedError{RetryAfter: time.Minute})
	if ready, _ := b.ScheduledReady("C1", PriorityDecision, 1); !ready {
		t.Fatal("an unregistered method's 429 must not hold chat.postMessage")
	}
	var nilB *SlackBudget
	if !nilB.Admit(MethodChatUpdate, PriorityTelemetry) {
		t.Fatal("nil budget is unlimited")
	}
}

func TestBudgetContentionNeverOverAdmits(t *testing.T) {
	b, _ := newTestBudget() // frozen clock: no refill
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if b.Admit(MethodChatUpdate, PriorityDecision) {
					admitted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 40 {
		t.Fatalf("admitted %d, want exactly 40", admitted.Load())
	}
}

func TestWithSlackPriorityDefaultsToDecision(t *testing.T) {
	if slackPriority(context.Background()) != PriorityDecision {
		t.Fatal("default must be decision")
	}
	if slackPriority(WithSlackPriority(context.Background(), PriorityStatus)) != PriorityStatus {
		t.Fatal("tagged priority lost")
	}
}

// posterAgainst builds the production poster against a stub Slack server.
func posterAgainst(t *testing.T, h http.HandlerFunc, b *SlackBudget) (*slackPoster, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	p := NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil }, srv.Client(), b).(*slackPoster)
	p.apiURL = srv.URL
	return p, &calls
}

func okSlack(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"channel":"C1","ts":"1.2"}`))
}

func TestPosterDeniedUpdateDoesNotCallSlack(t *testing.T) {
	b, _ := newTestBudget()
	drainTo(t, b, 0)
	p, calls := posterAgainst(t, okSlack, b)
	if err := p.Update(context.Background(), "C1", "1.2", "x"); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("Update err = %v", err)
	}
	if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("UpdateBlocks err = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("Slack was called %d times while denied", calls.Load())
	}
}

func TestPosterPriorityReachesBudget(t *testing.T) {
	b, _ := newTestBudget()
	drainTo(t, b, 5)
	p, calls := posterAgainst(t, okSlack, b)
	tele := WithSlackPriority(context.Background(), PriorityTelemetry)
	if err := p.UpdateBlocks(tele, "C1", "1.2", "x", nil); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("telemetry with 5 left: %v", err)
	}
	if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); err != nil {
		t.Fatalf("default (decision) with 5 left: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestPoster429DeniesTheNextCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
	}{
		{"retry-after header", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(http.StatusTooManyRequests)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c := newTestBudget()
			p, calls := posterAgainst(t, tc.h, b)
			err := p.Update(context.Background(), "C1", "1.2", "x")
			var rl *slack.RateLimitedError
			if !errors.As(err, &rl) {
				t.Fatalf("expected the slack rate limit error, got %v", err)
			}
			before := calls.Load()
			if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); !errors.Is(err, ErrSlackBudgetDenied) {
				t.Fatalf("next call must be denied, got %v", err)
			}
			if calls.Load() != before {
				t.Fatal("denied call reached Slack")
			}
			c.advance(21 * time.Second)
			if b.Admit(MethodChatUpdate, PriorityDecision) != true {
				t.Fatal("must admit once Retry-After passed")
			}
		})
	}
}

func TestPosterPostBlocksNotBudgeted(t *testing.T) {
	b, _ := newTestBudget()
	drainTo(t, b, 0)
	b.Observe(MethodChatUpdate, &slack.RateLimitedError{RetryAfter: time.Minute})
	p, calls := posterAgainst(t, okSlack, b)
	if _, err := p.PostBlocks(context.Background(), "C1", "", "x", nil); err != nil {
		t.Fatalf("PostBlocks must not be budgeted: %v", err)
	}
	if _, err := p.Post(context.Background(), "C1", "", "x"); err != nil {
		t.Fatalf("Post must not be budgeted: %v", err)
	}
	if err := p.DeleteMessage(context.Background(), "C1", "1.2"); err != nil && strings.Contains(err.Error(), "budget") {
		t.Fatalf("DeleteMessage must not be budgeted: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

// prioPoster records the budget priority each UpdateBlocks was issued at.
type prioPoster struct {
	*fakePoster
	prios map[string]Priority
}

func (p *prioPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, b []slack.Block) error {
	p.prios[ts] = slackPriority(ctx)
	return p.fakePoster.UpdateBlocks(ctx, ch, ts, fb, b)
}

func TestNotifierRootEditIsStatusPriorityAndGateEditIsDecision(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	pp := &prioPoster{fakePoster: e.fp, prios: map[string]Priority{}}
	e.n.poster = pp
	gateTs, rootTs := e.ls.row.GateTs.String, e.ls.row.RootTs
	e.state("running") // closes the open gate and refreshes the root
	if got, ok := pp.prios[gateTs]; !ok || got != PriorityDecision {
		t.Fatalf("gate close edit priority = %v (seen %v)", got, ok)
	}
	if got, ok := pp.prios[rootTs]; !ok || got != PriorityStatus {
		t.Fatalf("root edit priority = %v (seen %v)", got, ok)
	}
}

func TestDeniedGateEditFallsBackToEphemeral(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	ts := e.ls.row.GateTs.String
	e.fp.updateErr = fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	a := gateAction(ActionGateApprove, e.rc.ID)
	a.MessageTS = ts
	g.HandleBlockAction(context.Background(), a)
	if len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimApprove || sub.cl.settled != 1 {
		t.Fatalf("approval must still be claimed, submitted and settled: %+v settled %d", sub.cl.submits, sub.cl.settled)
	}
	assertNoLegacyGateVerdict(t, sub)
	last := e.fp.ephemerals[len(e.fp.ephemerals)-1]
	if !strings.Contains(last.text, "Plan approved") {
		t.Fatalf("a budget-denied gate edit must send the ephemeral: %+v", e.fp.ephemerals)
	}
}

// A 429 on chat.update itself (not just Update): the next UpdateBlocks is denied without reaching
// Slack until Retry-After has passed, and a 429 with no Retry-After header falls back to the
// default 30 s window. Both end to end through the production poster and a stub server.
func TestPosterUpdateBlocks429WindowEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry string // Retry-After header, "" = none
		wait  time.Duration
	}{
		{"retry-after header", "20", 20 * time.Second},
		{"no retry-after header", "", budgetDefaultRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, c := newTestBudget()
			var limited atomic.Bool
			limited.Store(true)
			p, calls := posterAgainst(t, func(w http.ResponseWriter, r *http.Request) {
				if limited.Load() {
					if tc.retry != "" {
						w.Header().Set("Retry-After", tc.retry)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				okSlack(w, r)
			}, b)
			err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil)
			if err == nil || errors.Is(err, ErrSlackBudgetDenied) {
				t.Fatalf("the first call must reach Slack and fail with its 429, got %v", err)
			}
			limited.Store(false)
			reached := calls.Load()
			for _, call := range []func() error{
				func() error { return p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil) },
				func() error { return p.Update(context.Background(), "C1", "1.2", "x") },
			} {
				if err := call(); !errors.Is(err, ErrSlackBudgetDenied) {
					t.Fatalf("inside the 429 window the call must be denied, got %v", err)
				}
			}
			if calls.Load() != reached {
				t.Fatal("a call denied by the 429 window reached Slack")
			}
			c.advance(tc.wait - time.Second)
			if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); !errors.Is(err, ErrSlackBudgetDenied) {
				t.Fatalf("still inside the window one second early, got %v", err)
			}
			c.advance(2 * time.Second)
			if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); err != nil {
				t.Fatalf("after the window the edit must go through: %v", err)
			}
		})
	}
}

// A 429 from chat.postMessage is a different method's limit: it must not close the chat.update
// budget.
func TestPostMessage429DoesNotPoisonChatUpdate(t *testing.T) {
	b, _ := newTestBudget()
	p, calls := posterAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "chat.postMessage") {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		okSlack(w, r)
	}, b)
	var rl *slack.RateLimitedError
	if _, err := p.PostBlocks(context.Background(), "C1", "", "x", nil); !errors.As(err, &rl) {
		t.Fatalf("postMessage must surface the slack 429, got %v", err)
	}
	if _, err := p.Post(context.Background(), "C1", "", "x"); !errors.As(err, &rl) {
		t.Fatalf("postMessage must surface the slack 429, got %v", err)
	}
	before := calls.Load()
	if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); err != nil {
		t.Fatalf("chat.update must still be admitted after a chat.postMessage 429: %v", err)
	}
	if err := p.Update(context.Background(), "C1", "1.2", "x"); err != nil {
		t.Fatalf("chat.update must still be admitted after a chat.postMessage 429: %v", err)
	}
	if calls.Load() != before+2 {
		t.Fatalf("both edits must reach Slack, calls %d -> %d", before, calls.Load())
	}
	if next := b.NextAdmit(MethodChatUpdate, PriorityDecision); next.After(b.now()) {
		t.Fatalf("the update budget gained a not-before from a postMessage 429: %v", next)
	}
}

// budgetEditPoster is a Poster whose edits go through the production poster's real admission
// budget, and everything else through the recording fake. It records each edit attempt with the
// target ts and the budget priority it was issued at.
type budgetEditPoster struct {
	*fakePoster
	real     *slackPoster
	attempts []budgetAttempt
}

type budgetAttempt struct {
	ts   string
	prio Priority
}

func (p *budgetEditPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, b []slack.Block) error {
	p.attempts = append(p.attempts, budgetAttempt{ts: ts, prio: slackPriority(ctx)})
	return p.real.UpdateBlocks(ctx, ch, ts, fb, b)
}

func budgetPosterOver(t *testing.T, b *SlackBudget) (*budgetEditPoster, *atomic.Int64) {
	t.Helper()
	real, calls := posterAgainst(t, okSlack, b)
	return &budgetEditPoster{fakePoster: &fakePoster{}, real: real}, calls
}

func exhaustedBudgetPoster(t *testing.T) (*budgetEditPoster, *atomic.Int64) {
	t.Helper()
	b, _ := newTestBudget()
	drainTo(t, b, 0)
	return budgetPosterOver(t, b)
}

// assertDecisionAttempts fails unless the poster saw exactly one edit attempt, at ts and decision
// priority.
func assertDecisionAttempts(t *testing.T, bp *budgetEditPoster, ts string) {
	t.Helper()
	if len(bp.attempts) != 1 || bp.attempts[0].ts != ts || bp.attempts[0].prio != PriorityDecision {
		t.Fatalf("want one admission for %s at decision priority, got %+v", ts, bp.attempts)
	}
}

// The gatekeeper's and replier's ephemeral fallbacks, driven by ErrSlackBudgetDenied from a really
// exhausted budget rather than an injected error.
func TestGatekeeperEphemeralFallbackOnExhaustedBudget(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	bp, calls := exhaustedBudgetPoster(t)
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
	g := NewGatekeeper(e.ls, sub, bp, nil)
	a := gateAction(ActionGateApprove, e.rc.ID)
	a.MessageTS = e.ls.row.GateTs.String
	g.HandleBlockAction(context.Background(), a)
	if len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimApprove || sub.cl.settled != 1 {
		t.Fatalf("the approval must still be claimed, submitted and settled: submits %+v settled %d", sub.cl.submits, sub.cl.settled)
	}
	assertNoLegacyGateVerdict(t, sub)
	assertDecisionAttempts(t, bp, a.MessageTS)
	if calls.Load() != 0 || len(bp.updateBlocks) != 0 {
		t.Fatal("the denied edit reached Slack")
	}
	if len(bp.ephemerals) == 0 || !strings.Contains(bp.ephemerals[len(bp.ephemerals)-1].text, "Plan approved") {
		t.Fatalf("an edit denied by the real budget must fall back to the ephemeral: %+v", bp.ephemerals)
	}
}

// A decision edit is admitted at decision priority whatever priority its caller's context carries:
// with 1 to 9 tokens left a telemetry-priority call is denied, yet the press's edit is delivered
// through the same real budget and nothing falls back.
func TestGatekeeperDecisionEditIsAdmittedWhileTelemetryIsDenied(t *testing.T) {
	for _, left := range []int{1, 5, 9} {
		t.Run(fmt.Sprintf("%d tokens left", left), func(t *testing.T) {
			e := newLiveEnv(t, "awaiting_approval")
			e.withPlan()
			e.state("awaiting_approval")
			b, _ := newTestBudget()
			drainTo(t, b, left)
			bp, calls := budgetPosterOver(t, b)
			if err := bp.real.UpdateBlocks(WithSlackPriority(context.Background(), PriorityTelemetry), "D1", "x", "x", nil); !errors.Is(err, ErrSlackBudgetDenied) {
				t.Fatalf("control: a telemetry call with %d tokens left must be denied, got %v", left, err)
			}
			sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
			g := NewGatekeeper(e.ls, sub, bp, nil)
			a := gateAction(ActionGateApprove, e.rc.ID)
			a.MessageTS = e.ls.row.GateTs.String
			g.HandleBlockAction(WithSlackPriority(context.Background(), PriorityTelemetry), a)

			if len(sub.cl.submits) != 1 {
				t.Fatalf("the approval must be submitted: %+v", sub.cl.submits)
			}
			assertDecisionAttempts(t, bp, a.MessageTS)
			if calls.Load() != 1 {
				t.Fatalf("the decision edit must reach Slack once, calls = %d", calls.Load())
			}
			if len(bp.ephemerals) != 0 {
				t.Fatalf("a delivered edit sends no fallback: %+v", bp.ephemerals)
			}
		})
	}
}

func TestReplierEphemeralFallbackOnExhaustedBudget(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, gateStateRejectPending)}
	sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
	cl := fs.wireClaims(sub)
	bp, calls := exhaustedBudgetPoster(t)
	r := NewReplier(fs, sub, bp, nil)
	r.HandleMessage(context.Background(), reply("wrong approach"))
	if len(cl.submits) != 1 || cl.submits[0].Kind != GateClaimReject || cl.settled != 1 {
		t.Fatalf("the rejection must still be claimed, submitted and settled: submits %+v settled %d", cl.submits, cl.settled)
	}
	assertNoLegacyGateVerdict(t, sub)
	assertDecisionAttempts(t, bp, "gate1")
	if calls.Load() != 0 || len(bp.updateBlocks) != 0 {
		t.Fatal("the denied edit reached Slack")
	}
	if len(bp.ephemerals) == 0 || !strings.Contains(bp.ephemerals[len(bp.ephemerals)-1].text, "Plan rejected") {
		t.Fatalf("an edit denied by the real budget must fall back to the ephemeral: %+v", bp.ephemerals)
	}
}

func TestBudgetNextAdmit(t *testing.T) {
	b, c := newTestBudget()
	if !b.NextAdmit(MethodChatUpdate, PriorityTelemetry).Equal(c.now()) {
		t.Fatal("a full bucket admits now")
	}
	drainTo(t, b, 0)
	// Status needs 5 free tokens at 40 a minute: 7.5 s.
	if got := b.NextAdmit(MethodChatUpdate, PriorityStatus).Sub(c.now()); got != 7500*time.Millisecond {
		t.Fatalf("status next admission in %v, want 7.5s", got)
	}
	c.advance(7500 * time.Millisecond)
	if !b.Admit(MethodChatUpdate, PriorityStatus) {
		t.Fatal("NextAdmit named a time the budget did not admit at")
	}
	b.Observe(MethodChatUpdate, &slack.RateLimitedError{RetryAfter: time.Minute})
	if got := b.NextAdmit(MethodChatUpdate, PriorityDecision).Sub(c.now()); got != time.Minute {
		t.Fatalf("inside a 429 window the next admission is its end, got %v", got)
	}
	if !b.NextAdmit(methodUnregisteredForTest, PriorityDecision).IsZero() {
		t.Fatal("an unbudgeted method has no admission time")
	}
}

// A 429 that lands while another call is still looking up the bot token closes the budget for that
// call: it is admitted after the lookup, so it sees the window and never reaches Slack. Through the
// production poster against a stub server.
func TestPoster429DuringTheTokenLookupDeniesTheFollowingCall(t *testing.T) {
	b, _ := newTestBudget()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	entered, release := make(chan struct{}), make(chan struct{})
	var lookups atomic.Int64
	p := NewPoster(func(context.Context) (string, error) {
		if lookups.Add(1) == 1 {
			close(entered)
			<-release // the first call waits inside the token lookup
		}
		return "xoxb-test", nil
	}, srv.Client(), b).(*slackPoster)
	p.apiURL = srv.URL

	first := make(chan error, 1)
	go func() { first <- p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil) }()
	<-entered
	var rl *slack.RateLimitedError
	if err := p.UpdateBlocks(context.Background(), "C1", "1.2", "x", nil); !errors.As(err, &rl) {
		t.Fatalf("the second call must reach Slack and be rate limited, got %v", err)
	}
	close(release)
	if err := <-first; !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("the call that was in the token lookup must be denied by the 429, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("only the second call may reach Slack, got %d", calls.Load())
	}
}

// The card writer, the drain and the inbound handlers share ONE budget through the one production
// poster. With a frozen clock and far more attempts than tokens, the outcome is the same however
// the goroutines interleave: the writer's telemetry and status edits, racing each other, take the
// bucket down to the status reserve (36 admitted, telemetry at most 31), and the drain's and the
// inbound handler's decision edits, racing each other, take the 4 that are left, never more.
func TestPosterSharedBudgetUnderWriterDrainAndInboundContention(t *testing.T) {
	b, _ := newTestBudget()
	p, calls := posterAgainst(t, okSlack, b)
	phase := func(workers ...func(ctx context.Context) error) (admitted []int64) {
		admitted = make([]int64, len(workers))
		var wg sync.WaitGroup
		for w, call := range workers {
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 40; i++ {
						switch err := call(context.Background()); {
						case err == nil:
							atomic.AddInt64(&admitted[w], 1)
						case !errors.Is(err, ErrSlackBudgetDenied):
							t.Errorf("unexpected error: %v", err)
							return
						}
					}
				}()
			}
		}
		wg.Wait()
		return admitted
	}
	edit := func(prio Priority) func(context.Context) error {
		return func(ctx context.Context) error {
			return p.UpdateBlocks(WithSlackPriority(ctx, prio), "C1", "1.2", "x", nil)
		}
	}
	writer := phase(edit(PriorityTelemetry), edit(PriorityStatus))
	if writer[0]+writer[1] != 36 || writer[0] > 31 {
		t.Fatalf("the card writer's edits must stop at the status reserve: telemetry=%d status=%d", writer[0], writer[1])
	}
	rest := phase(
		func(ctx context.Context) error {
			return p.Update(WithSlackPriority(ctx, PriorityDecision), "C1", "1.2", "x")
		}, // inbound
		edit(PriorityDecision), // the drain's gate edit
	)
	if rest[0]+rest[1] != 4 {
		t.Fatalf("decisions must take exactly the 4 tokens left: %v", rest)
	}
	if calls.Load() != int64(budgetCapacity) {
		t.Fatalf("Slack must see exactly the capacity, got %d", calls.Load())
	}
}

// The writer's invalid_blocks retry (the plan as a list) is its own admission: a card edit that
// Slack refuses spends a token, and the retry needs another one.
func TestCardInvalidBlocksRetryIsAdmittedIndependently(t *testing.T) {
	run := func(t *testing.T, left int) (calls int64, retried bool) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		b, _ := newTestBudget()
		drainTo(t, b, left)
		var n atomic.Int64
		real, count := posterAgainst(t, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_blocks"}`))
				return
			}
			okSlack(w, r)
		}, b)
		e.n.poster = &budgetCardPoster{cardPoster: e.fp, real: real}
		e.bumpNote("changed")
		e.n.markCard(e.id, PriorityStatus)
		e.writer()
		return count.Load(), n.Load() > 1
	}
	t.Run("a token for the retry", func(t *testing.T) {
		calls, retried := run(t, 10)
		if calls != 2 || !retried {
			t.Fatalf("the refused edit and its retry must both be admitted: calls=%d", calls)
		}
	})
	t.Run("no token for the retry", func(t *testing.T) {
		calls, retried := run(t, 5) // status is admitted at 5 free, not at 4
		if calls != 1 || retried {
			t.Fatalf("the retry must be denied by its own admission, not ride the first: calls=%d", calls)
		}
	})
}

// budgetCardPoster sends card edits through the production poster's budget and everything else to
// the recording card poster.
type budgetCardPoster struct {
	*cardPoster
	real *slackPoster
}

func (p *budgetCardPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, b []slack.Block) error {
	return p.real.UpdateBlocks(ctx, ch, ts, fb, b)
}

// drainMethod consumes decision tokens from method until it holds exactly left.
func drainMethod(t *testing.T, b *SlackBudget, method string, capacity, left int) {
	t.Helper()
	for i := 0; i < capacity-left; i++ {
		if !b.Admit(method, PriorityDecision) {
			t.Fatalf("%s: drain denied at %d", method, i)
		}
	}
}

// admitAll counts how many decision admissions method grants before the first denial, up to max.
func admitAll(b *SlackBudget, method string, max int) int {
	n := 0
	for n < max && b.Admit(method, PriorityDecision) {
		n++
	}
	return n
}

func TestBudgetViewsPublishAdmits80ThenDenies(t *testing.T) {
	b, _ := newTestBudget()
	if got := admitAll(b, MethodViewsPublish, 200); got != 80 {
		t.Fatalf("views.publish admitted %d, want exactly its capacity of 80", got)
	}
	if b.Admit(MethodViewsPublish, PriorityDecision) {
		t.Fatal("the 81st views.publish must be denied")
	}
}

func TestBudgetViewsPublishRefillsAt80PerMinute(t *testing.T) {
	b, c := newTestBudget()
	drainMethod(t, b, MethodViewsPublish, 80, 0)
	if b.Admit(MethodViewsPublish, PriorityDecision) {
		t.Fatal("empty bucket admitted")
	}
	// 80 per minute is 0.75 s per token.
	c.advance(700 * time.Millisecond)
	if b.Admit(MethodViewsPublish, PriorityDecision) {
		t.Fatal("no token may have refilled after 0.7 s at 80/min")
	}
	c.advance(100 * time.Millisecond) // 0.8 s in all
	if !b.Admit(MethodViewsPublish, PriorityDecision) {
		t.Fatal("one token must have refilled after 0.8 s at 80/min")
	}
	if b.Admit(MethodViewsPublish, PriorityDecision) {
		t.Fatal("only one token refilled")
	}
	c.advance(time.Minute) // a minute refills 80 (the whole bucket)
	if got := admitAll(b, MethodViewsPublish, 200); got != 80 {
		t.Fatalf("a minute's refill admitted %d, want 80", got)
	}
	c.advance(time.Hour) // capped at capacity
	if got := admitAll(b, MethodViewsPublish, 200); got != 80 {
		t.Fatalf("refill must cap at 80, admitted %d", got)
	}
}

func TestBudgetPerMethodBucketsAreIndependentAndChatUpdateStays40(t *testing.T) {
	for _, tc := range []struct {
		method   string
		capacity int
	}{
		{MethodChatUpdate, 40},
		{MethodViewsPublish, 80},
		{MethodChatGetPermalink, 40},
	} {
		t.Run(tc.method, func(t *testing.T) {
			b, _ := newTestBudget()
			if got := admitAll(b, tc.method, 200); got != tc.capacity {
				t.Fatalf("%s admitted %d, want its capacity %d", tc.method, got, tc.capacity)
			}
			for _, other := range []string{MethodChatUpdate, MethodViewsPublish, MethodChatGetPermalink} {
				if other == tc.method {
					continue
				}
				if !b.Admit(other, PriorityDecision) {
					t.Fatalf("draining %s must not touch %s", tc.method, other)
				}
			}
		})
	}
	b, c := newTestBudget()
	drainMethod(t, b, MethodChatUpdate, 40, 0)
	c.advance(1500 * time.Millisecond) // 1 token at 40/min, where 80/min would have given 2
	if got := admitAll(b, MethodChatUpdate, 10); got != 1 {
		t.Fatalf("chat.update refilled %d tokens in 1.5 s, want 1 (40/min)", got)
	}
}

func TestBudgetChatGetPermalinkRefillsAt40PerMinute(t *testing.T) {
	b, c := newTestBudget()
	drainMethod(t, b, MethodChatGetPermalink, 40, 0)
	c.advance(1500 * time.Millisecond)
	if got := admitAll(b, MethodChatGetPermalink, 10); got != 1 {
		t.Fatalf("chat.getPermalink refilled %d tokens in 1.5 s, want 1 (40/min)", got)
	}
}

// NextAdmit reads the same per-method rate: views.publish is 0.75 s per token, so a priority
// that needs 5 free tokens from an empty bucket waits 3.75 s there (7.5 s on chat.update).
func TestBudgetNextAdmitUsesTheMethodsRefillRate(t *testing.T) {
	b, c := newTestBudget()
	drainMethod(t, b, MethodViewsPublish, 80, 0)
	drainMethod(t, b, MethodChatUpdate, 40, 0)
	if got := b.NextAdmit(MethodViewsPublish, PriorityStatus).Sub(c.now()); got != 3750*time.Millisecond {
		t.Fatalf("views.publish status next admission in %v, want 3.75s", got)
	}
	if got := b.NextAdmit(MethodChatUpdate, PriorityStatus).Sub(c.now()); got != 7500*time.Millisecond {
		t.Fatalf("chat.update status next admission in %v, want 7.5s", got)
	}
	c.advance(3750 * time.Millisecond)
	if !b.Admit(MethodViewsPublish, PriorityStatus) {
		t.Fatal("NextAdmit named a time views.publish did not admit at")
	}
}

func TestBudgetAdmissibleConsumesNothing(t *testing.T) {
	for _, method := range []string{MethodChatUpdate, MethodViewsPublish, MethodChatGetPermalink} {
		t.Run(method, func(t *testing.T) {
			b, c := newTestBudget()
			capacity := map[string]int{MethodChatUpdate: 40, MethodViewsPublish: 80, MethodChatGetPermalink: 40}[method]
			for i := 0; i < 1000; i++ {
				if !b.Admissible(method, PriorityTelemetry) {
					t.Fatalf("a full bucket must be admissible (call %d)", i)
				}
			}
			if got := admitAll(b, method, 200); got != capacity {
				t.Fatalf("Admissible consumed tokens: Admit then admitted %d of %d", got, capacity)
			}
			if b.Admissible(method, PriorityDecision) {
				t.Fatal("an empty bucket must not be admissible")
			}
			// Not admissible must not mean "advanced the clock": the refill still arrives on schedule.
			for i := 0; i < 100; i++ {
				b.Admissible(method, PriorityDecision)
			}
			c.advance(time.Minute)
			if got := admitAll(b, method, 200); got != capacity {
				t.Fatalf("a minute's refill admitted %d after polling Admissible, want %d", got, capacity)
			}
		})
	}
}

func TestBudgetAdmissibleNilAndUnregistered(t *testing.T) {
	var nilB *SlackBudget
	if !nilB.Admissible(MethodViewsPublish, PriorityTelemetry) {
		t.Fatal("a nil budget admits")
	}
	b, _ := newTestBudget()
	drainMethod(t, b, MethodChatUpdate, 40, 0)
	if !b.Admissible("chat.postMessage", PriorityTelemetry) {
		t.Fatal("an unregistered method admits")
	}
}

// Admissible answers exactly what Admit would, in every state: bucket level against each
// priority's reserve, the 429 window before, inside and after, and a partial refill. Two budgets
// on one fake clock take the same steps; one is asked, the other is admitted.
func TestBudgetAdmissibleAgreesWithAdmit(t *testing.T) {
	caps := map[string]int{MethodChatUpdate: 40, MethodViewsPublish: 80, MethodChatGetPermalink: 40}
	prios := []Priority{PriorityTelemetry, PriorityStatus, PriorityTerminal, PriorityDecision}
	for method, capacity := range caps {
		for _, left := range []int{capacity, capacity - 1, 11, 10, 9, 6, 5, 4, 3, 2, 1, 0} {
			for _, window := range []time.Duration{0, 5 * time.Second} { // 429 retry-after, 0 = none
				for _, wait := range []time.Duration{0, 400 * time.Millisecond, 3 * time.Second, 6 * time.Second, time.Minute} {
					clk := &budgetClock{t: time.Unix(1_700_000_000, 0)}
					asked, admitted := newSlackBudget(clk.now), newSlackBudget(clk.now)
					for _, b := range []*SlackBudget{asked, admitted} {
						drainMethod(t, b, method, capacity, left)
						if window > 0 {
							b.Observe(method, &slack.RateLimitedError{RetryAfter: window})
						}
					}
					clk.advance(wait)
					for _, prio := range prios {
						want := admitted.Admit(method, prio)
						if got := asked.Admissible(method, prio); got != want {
							t.Fatalf("%s left=%d window=%v wait=%v prio=%d: Admissible=%v, Admit=%v",
								method, left, window, wait, prio, got, want)
						}
						if want { // restore the token the reference Admit took
							admitted.mu.Lock()
							admitted.methods[method].tokens++
							admitted.mu.Unlock()
						}
					}
				}
			}
		}
	}
}

// advancingClock moves one step on EVERY read, as the wall clock does between two calls.
type advancingClock struct {
	mu   sync.Mutex
	t    time.Time
	step time.Duration
}

func (c *advancingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(c.step)
	return c.t
}

// The wall-clock regression: a pre-read gate built as `!NextAdmit(...).After(now)` with an EARLIER
// now never passes, because the later NextAdmit read is always after it, even with a full bucket.
// Admissible takes one clock read, so a full bucket is admissible however fast the clock runs, and
// an empty one still is not.
func TestBudgetAdmissibleHoldsOnAClockThatAdvancesEveryRead(t *testing.T) {
	clk := &advancingClock{t: time.Unix(1_700_000_000, 0), step: time.Millisecond}
	b := newSlackBudget(clk.now)
	for _, method := range []string{MethodChatUpdate, MethodViewsPublish, MethodChatGetPermalink} {
		for _, prio := range []Priority{PriorityTelemetry, PriorityStatus, PriorityTerminal, PriorityDecision} {
			if !b.Admissible(method, prio) {
				t.Fatalf("%s prio %d: a full bucket must be admissible on an advancing clock", method, prio)
			}
		}
	}
	// The failure mode being guarded: the NextAdmit comparison with an earlier reading.
	earlier := clk.now()
	if !b.NextAdmit(MethodViewsPublish, PriorityTelemetry).After(earlier) {
		t.Fatal("control: NextAdmit read after `earlier` is after it even for a full bucket, which is why the gate must not compare them")
	}
	drainMethod(t, b, MethodViewsPublish, 80, 0)
	if b.Admissible(MethodViewsPublish, PriorityDecision) {
		t.Fatal("an empty bucket must not be admissible on an advancing clock")
	}
}

// chat.postMessage is registered hold-only: Admit and the non-consuming Admissible both treat it as
// unbudgeted, at every priority, and agree with each other (the App Home's pre-read gate and the
// consuming call must never disagree on a method).
func TestBudgetHoldOnlyPostMessageIsUnbudgetedInAdmitAndAdmissible(t *testing.T) {
	b, _ := newTestBudget()
	for _, prio := range []Priority{PriorityTelemetry, PriorityStatus} {
		for i := 0; i < 3; i++ {
			if !b.Admissible(MethodChatPostMessage, prio) {
				t.Fatalf("Admissible(chat.postMessage, %v) refused a hold-only method", prio)
			}
			if !b.Admit(MethodChatPostMessage, prio) {
				t.Fatalf("Admit(chat.postMessage, %v) refused a hold-only method", prio)
			}
		}
	}
}
