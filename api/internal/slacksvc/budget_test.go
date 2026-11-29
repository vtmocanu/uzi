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

	"github.com/slack-go/slack"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestBudget() (*SlackBudget, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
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
	if !b.Admit("chat.postMessage", PriorityTelemetry) {
		t.Fatal("unregistered methods are unbudgeted")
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
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	a := gateAction(ActionGateApprove, e.rc.ID)
	a.MessageTS = ts
	g.HandleBlockAction(context.Background(), a)
	if len(sub.approvals) != 1 {
		t.Fatalf("approval must still be recorded: %+v", sub.approvals)
	}
	last := e.fp.ephemerals[len(e.fp.ephemerals)-1]
	if !strings.Contains(last.text, "Plan approved") {
		t.Fatalf("a budget-denied gate edit must send the ephemeral: %+v", e.fp.ephemerals)
	}
}
