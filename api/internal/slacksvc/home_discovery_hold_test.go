package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Tests of the Retry-After hold on install discovery: the poster's per-token deadline and how the
// Home publisher waits it out. They use the poster's injectable clock.

// replyAdvancing makes method advance clock by d per request, then answer status with Retry-After
// header retryAfter (omitted when empty) and, for a 200, body.
func replyAdvancing(s *homeSlackServer, method string, clock *hpClock, d time.Duration, status int, retryAfter, body string) {
	s.on(method, func(w http.ResponseWriter, _ *http.Request) {
		clock.Advance(d)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

// deferredUntil is the deadline of err when it is a deferred discovery.
func deferredUntil(t *testing.T, err error) time.Time {
	t.Helper()
	var d *homeInstallDeferredError
	if !errors.As(err, &d) {
		t.Fatalf("err = %v, want a deferred install discovery", err)
	}
	return d.until
}

func TestInstallClientHoldIsReceiptTimePlusRetryAfter(t *testing.T) {
	s := newHomeSlackServer(t)
	clock := newHPClock()
	replyAdvancing(s, "auth.test", clock, 2*time.Second, http.StatusOK, "", authTestGrid)
	replyAdvancing(s, "bots.info", clock, 2*time.Second, http.StatusTooManyRequests, "17", "")
	p, _ := homePosterOver(t, s, nil)
	p.now = clock.Now
	t0 := clock.at()

	_, _, err := p.InstallClient(context.Background())
	// Two requests of 2 s each pass before the 429 is received, then 17 s of Retry-After.
	want := t0.Add(4*time.Second + 17*time.Second)
	if got := deferredUntil(t, err); !got.Equal(want) {
		t.Fatalf("until = %v, want %v (receipt time + Retry-After)", got, want)
	}
	var d *homeInstallDeferredError
	if !errors.As(err, &d) || d.Unwrap() == nil {
		t.Fatalf("the deferral must wrap the Slack error: %v", err)
	}
}

func TestInstallClientMakesNoRequestBeforeTheDeadlineAndResumesAfter(t *testing.T) {
	s := newHomeSlackServer(t)
	clock := newHPClock()
	s.reply("auth.test", authTestGrid)
	replyAdvancing(s, "bots.info", clock, 0, http.StatusTooManyRequests, "17", "")
	p, _ := homePosterOver(t, s, nil)
	p.now = clock.Now
	ctx := context.Background()

	_, _, err := p.InstallClient(ctx)
	until := deferredUntil(t, err)
	if want := clock.at().Add(17 * time.Second); !until.Equal(want) {
		t.Fatalf("until = %v, want %v", until, want)
	}
	total := s.total()

	clock.Set(until.Add(-time.Millisecond))
	_, _, err = p.InstallClient(ctx)
	if got := deferredUntil(t, err); !got.Equal(until) {
		t.Fatalf("held call: until = %v, want %v", got, until)
	}
	if s.total() != total {
		t.Fatalf("a call 1ms before the deadline made %d requests, want none", s.total()-total)
	}

	// At the deadline discovery runs again; this time Slack answers, and the key is cached.
	s.reply("bots.info", botsInfoApp)
	clock.Set(until)
	_, key, err := p.InstallClient(ctx)
	if err != nil || key != "E1|T1|A1" {
		t.Fatalf("after the deadline: key %q err %v", key, err)
	}
	total = s.total()
	if _, _, err := p.InstallClient(ctx); err != nil || s.total() != total {
		t.Fatalf("a cached key must cost no request: err %v, %d new requests", err, s.total()-total)
	}
}

func TestInstallClientRateLimitWithoutRetryAfterWaitsTheBudgetDefault(t *testing.T) {
	s := newHomeSlackServer(t)
	clock := newHPClock()
	s.reply("auth.test", authTestGrid)
	replyAdvancing(s, "bots.info", clock, 0, http.StatusTooManyRequests, "", "")
	p, _ := homePosterOver(t, s, nil)
	p.now = clock.Now

	_, _, err := p.InstallClient(context.Background())
	if want := clock.at().Add(budgetDefaultRetry); !deferredUntil(t, err).Equal(want) {
		t.Fatalf("until = %v, want %v", deferredUntil(t, err), want)
	}
}

func TestInstallClientAuthTestRateLimitHoldsWithoutBotsInfo(t *testing.T) {
	s := newHomeSlackServer(t)
	clock := newHPClock()
	replyAdvancing(s, "auth.test", clock, 0, http.StatusTooManyRequests, "9", "")
	s.reply("bots.info", botsInfoApp)
	p, _ := homePosterOver(t, s, nil)
	p.now = clock.Now
	ctx := context.Background()

	_, _, err := p.InstallClient(ctx)
	if want := clock.at().Add(9 * time.Second); !deferredUntil(t, err).Equal(want) {
		t.Fatalf("until = %v, want %v", deferredUntil(t, err), want)
	}
	_, _, err = p.InstallClient(ctx)
	deferredUntil(t, err)
	if s.count("auth.test") != 1 || s.count("bots.info") != 0 {
		t.Fatalf("auth.test=%d bots.info=%d, want 1 and 0", s.count("auth.test"), s.count("bots.info"))
	}
}

func TestInstallClientOtherDiscoveryErrorsRecordNoHold(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("auth.test", authTestGrid)
	s.reply("bots.info", `{"ok":false,"error":"bot_not_found"}`)
	p, _ := homePosterOver(t, s, nil)
	ctx := context.Background()

	for i := 1; i <= 2; i++ {
		_, _, err := p.InstallClient(ctx)
		var d *homeInstallDeferredError
		if err == nil || errors.As(err, &d) {
			t.Fatalf("call %d: err = %v, want a plain failure", i, err)
		}
		if got := s.count("bots.info"); got != i {
			t.Fatalf("after call %d: bots.info calls = %d, want %d (no hold)", i, got, i)
		}
	}
}

func TestInstallClientHoldsEveryRateLimitedTokenAndPrunesExpiredOnes(t *testing.T) {
	s := newHomeSlackServer(t)
	clock := newHPClock()
	s.reply("auth.test", authTestGrid)
	replyAdvancing(s, "bots.info", clock, 0, http.StatusTooManyRequests, "17", "")
	var mu sync.Mutex
	token := ""
	p := NewPoster(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return token, nil
	}, s.srv.Client(), nil).(*slackPoster)
	p.apiURL = s.srv.URL
	p.now = clock.Now
	ctx := context.Background()
	use := func(tok string) {
		mu.Lock()
		token = tok
		mu.Unlock()
	}

	const n = 9 // more than the install key cache holds
	for i := 0; i < n; i++ {
		use(fmt.Sprintf("xoxb-home-%d", i))
		_, _, err := p.InstallClient(ctx)
		deferredUntil(t, err)
	}
	total := s.total()
	for i := 0; i < n; i++ {
		use(fmt.Sprintf("xoxb-home-%d", i))
		_, _, err := p.InstallClient(ctx)
		deferredUntil(t, err)
	}
	if s.total() != total {
		t.Fatalf("%d of %d rate-limited tokens lost their deadline (%d new requests)", (s.total()-total)/2, n, s.total()-total)
	}

	// Past every deadline a new rate limit prunes the expired ones.
	clock.Advance(time.Minute)
	use("xoxb-home-new")
	_, _, err := p.InstallClient(ctx)
	deferredUntil(t, err)
	p.installMu.Lock()
	held := len(p.installWait)
	p.installMu.Unlock()
	if held != 1 {
		t.Fatalf("%d deadlines held after the others expired, want only the new token's", held)
	}
}

// A change, a permalink fill and an owner job that run while discovery is held are re-queued at the
// deadline plus a millisecond with their failure counts untouched, and make no discovery request.
func TestHomeRateLimitedDiscoveryDefersChangeFillAndOwnerJobsWithoutFailures(t *testing.T) {
	e := newHPEnv(t)
	s := newHomeSlackServer(t)
	s.reply("auth.test", authTestGrid)
	replyAdvancing(s, "bots.info", e.clock, 0, http.StatusTooManyRequests, "17", "")
	poster, _ := homePosterOver(t, s, e.budget)
	poster.now = e.clock.Now
	pub, err := newHomePublisher(e.cfg, &hpDiscoveryAPI{hpSlack: e.slack, poster: poster})
	if err != nil {
		t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = pub

	deadline := e.clock.at().Add(17 * time.Second)
	wake := deadline.Add(time.Millisecond)

	// A hook clear runs first and records the hold.
	e.pub.LinkChanged([]string{"U2"}, uuid.Nil)
	e.drain()
	if a, b := s.count("auth.test"), s.count("bots.info"); a != 1 || b != 1 {
		t.Fatalf("auth.test=%d bots.info=%d, want 1 and 1", a, b)
	}

	// Jobs that were already failing twice, ready now, run while the hold is active.
	const priorFails = 2
	changeKey := homeOpenKey{origin: "T1", slack: "U5"}
	fillKey := homeOpenKey{origin: "T1", slack: "U6"}
	owner := uuid.New()
	e.pub.changes.put(changeKey, &homeOpenJob{kind: homeRefreshChange, origin: "T1", slack: "U5", fails: priorFails})
	e.pub.fills.put(fillKey, &homeFill{origin: "T1", slack: "U6", fails: priorFails,
		targets: []homeFillTarget{{run: uuid.New(), channel: "D1", ts: "1.1"}}})
	e.pub.mu.Lock()
	e.pub.hookOwners.put(owner, &homeOwnerJob{owner: owner, fails: priorFails})
	e.pub.mu.Unlock()
	e.drain()

	if a, b := s.count("auth.test"), s.count("bots.info"); a != 1 || b != 1 {
		t.Fatalf("held jobs made auth.test=%d bots.info=%d requests, want 1 and 1", a, b)
	}
	if j, ok := e.pub.changes.get(changeKey); !ok || !j.readyAt.Equal(wake) || j.fails != priorFails {
		t.Errorf("change job not deferred to %v with %d fails: %+v ok=%v", wake, priorFails, j, ok)
	}
	if f, ok := e.pub.fills.get(fillKey); !ok || !f.readyAt.Equal(wake) || f.fails != priorFails {
		t.Errorf("fill job not deferred to %v with %d fails: %+v ok=%v", wake, priorFails, f, ok)
	}
	if j, ok := e.pub.hookOwners.get(owner); !ok || !j.readyAt.Equal(wake) || j.fails != priorFails {
		t.Errorf("owner job not deferred to %v with %d fails: %+v ok=%v", wake, priorFails, j, ok)
	}
}

// The publisher waits a rate-limited discovery out: queued hook clears and a queued open all wake a
// millisecond past the deadline, count no failure, and run again once it has passed.
func TestHomeRateLimitedDiscoveryWakesJobsAtTheDeadlineWithoutFailures(t *testing.T) {
	e := newHPEnv(t)
	e.open("U2", "")
	e.open("U3", "")
	e.drain()
	e.store.unlink("U2")
	e.store.unlink("U3")

	s := newHomeSlackServer(t)
	s.reply("auth.test", authTestGrid)
	replyAdvancing(s, "bots.info", e.clock, 0, http.StatusTooManyRequests, "17", "")
	poster, _ := homePosterOver(t, s, e.budget)
	poster.now = e.clock.Now
	pub, err := newHomePublisher(e.cfg, &hpDiscoveryAPI{hpSlack: e.slack, poster: poster})
	if err != nil {
		t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = pub

	deadline := e.clock.at().Add(17 * time.Second)
	wake := deadline.Add(time.Millisecond)
	e.pub.putHookClear("U3", time.Time{}, 2) // already failing: the wait must not add to it, and resets it
	e.pub.LinkChanged([]string{"U2"}, uuid.Nil)
	e.open("U1", "")
	e.drain()

	if a, b := s.count("auth.test"), s.count("bots.info"); a != 1 || b != 1 {
		t.Fatalf("auth.test=%d bots.info=%d, want 1 and 1", a, b)
	}
	for _, id := range []string{"U2", "U3"} {
		c, ok := e.pub.hookIDs.get(id)
		if !ok {
			t.Fatalf("%s's hook clear is not queued", id)
		}
		if !c.readyAt.Equal(wake) || c.fails != 0 {
			t.Errorf("%s: readyAt %v fails %d, want %v and 0", id, c.readyAt, c.fails, wake)
		}
	}
	o, ok := e.pub.opens.get(homeOpenKey{origin: e.slack.key, slack: "U1"})
	if !ok || !o.readyAt.Equal(wake) {
		t.Errorf("the open is not deferred to %v: %+v ok=%v", wake, o, ok)
	}
	if next, ok := e.pub.nextWake(); !ok || !next.Equal(wake) {
		t.Errorf("nextWake = %v %v, want %v", next, ok, wake)
	}
	if warns := warnLines(e.logs.String()); len(warns) != 0 {
		t.Errorf("a rate-limited discovery warned: %s", warns[0])
	}

	// Past the deadline discovery runs again, succeeds, and the clears proceed.
	s.reply("bots.info", botsInfoApp)
	e.clock.Set(wake)
	e.drain()
	if a, b := s.count("auth.test"), s.count("bots.info"); a != 2 || b != 2 {
		t.Fatalf("after the deadline auth.test=%d bots.info=%d, want 2 and 2", a, b)
	}
	for _, id := range []string{"U2", "U3"} {
		if e.view(id) != "link" {
			t.Errorf("%s shows %q after the deadline, want the link prompt", id, e.view(id))
		}
	}
}
