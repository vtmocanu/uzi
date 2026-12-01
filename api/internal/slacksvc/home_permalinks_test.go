package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// The App Home thread links (PRD #4848 D8, plan section 5 "Permalinks"), on the publisher's fakes
// (home_publisher_test.go) plus a fake delivery verifier and the fake chat.getPermalink below. The
// anchors live in hpStore (home_changes_test.go).

// ---- the fakes -------------------------------------------------------------------------------

type hpDM struct {
	channel, slack string
	verdict        Verdict
}

// hpVerifier is the delivery verifier: where each owner is reachable.
type hpVerifier struct {
	mu    sync.Mutex
	dm    map[uuid.UUID]hpDM
	calls int
}

var _ HomeVerifier = (*hpVerifier)(nil)

func newHPVerifier() *hpVerifier { return &hpVerifier{dm: map[uuid.UUID]hpDM{}} }

func (v *hpVerifier) set(owner uuid.UUID, channel, slackID string, verdict Verdict) {
	v.mu.Lock()
	v.dm[owner] = hpDM{channel: channel, slack: slackID, verdict: verdict}
	v.mu.Unlock()
}

func (v *hpVerifier) VerifiedDM(_ context.Context, owner uuid.UUID) (string, string, Verdict) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	d, ok := v.dm[owner]
	if !ok {
		return "", "", VerdictUndeliverable
	}
	if d.verdict != VerdictMatch {
		return "", "", d.verdict
	}
	return d.channel, d.slack, VerdictMatch
}

func (v *hpVerifier) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

type hpPermaAct int

const (
	permaOK   hpPermaAct = iota // answer with a permalink
	permaDeny                   // the budget refuses: no call is made
	perma429                    // HTTP 429 with a Retry-After
	permaErr                    // any other error
)

type hpPermalinkCall struct {
	ord         int
	at          time.Time
	channel, ts string
	prio        Priority
	outcome     string
}

type hpPermaRule struct {
	match func(hpPermalinkCall) bool
	act   hpPermaAct
	retry time.Duration
	left  int // calls it still applies to; negative = unlimited
}

// hpPermalink is the permalink the fake Slack answers with.
func hpPermalink(channel, ts string) string {
	return "https://acme.slack.com/archives/" + channel + "/p" + strings.ReplaceAll(ts, ".", "")
}

// hpTS is a message timestamp for run n.
func hpTS(n int) string { return fmt.Sprintf("1700000000.%06d", n) }

func anyPerma(hpPermalinkCall) bool { return true }

// regexpRunID finds the run id of a row's button url.
var regexpRunID = regexp.MustCompile(`/runs/([0-9a-f-]{36})`)

func (s *hpSlack) permaRule(match func(hpPermalinkCall) bool, act hpPermaAct, times int, retry time.Duration) {
	s.mu.Lock()
	s.permaRules = append(s.permaRules, &hpPermaRule{match: match, act: act, left: times, retry: retry})
	s.mu.Unlock()
}

// GetPermalink is chat.getPermalink on the shared budget, as the production poster spends it: the
// admission is consumed immediately before the call, and a 429 is fed back to the budget.
func (s *hpSlack) GetPermalink(ctx context.Context, _ *homeClient, channel, ts string) (string, error) {
	prio := slackPriority(ctx)
	s.mu.Lock()
	s.ord++
	call := hpPermalinkCall{ord: s.ord, at: s.clock.at(), channel: channel, ts: ts, prio: prio}
	act := permaOK
	var retry time.Duration
	for _, r := range s.permaRules {
		if r.left != 0 && r.match(call) {
			if r.left > 0 {
				r.left--
			}
			act, retry = r.act, r.retry
			break
		}
	}
	fn, hook := s.permalink, s.onPermalink
	s.mu.Unlock()

	if act == permaDeny || !s.budget.Admit(MethodChatGetPermalink, prio) {
		s.mu.Lock()
		s.permaDenied++
		s.mu.Unlock()
		return "", ErrSlackBudgetDenied
	}
	var link string
	var err error
	switch act {
	case perma429:
		if retry <= 0 {
			retry = 30 * time.Second
		}
		raw := &slack.RateLimitedError{RetryAfter: retry}
		s.budget.Observe(MethodChatGetPermalink, raw)
		call.outcome, err = "429", fmt.Errorf("slack chat.getPermalink: %w", raw)
	case permaErr:
		call.outcome, err = "error", errors.New("slack chat.getPermalink: message_not_found")
	default:
		call.outcome, link = "ok", hpPermalink(channel, ts)
		if fn != nil {
			link = fn(channel, ts)
		}
	}
	s.mu.Lock()
	s.perma = append(s.perma, call)
	s.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	return link, err
}

func (s *hpSlack) permalinkCalls() []hpPermalinkCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]hpPermalinkCall(nil), s.perma...)
}

// ---- helpers ---------------------------------------------------------------------------------

// hpLinkEnv is an environment whose publisher has a verifier, with every row of data a run of U1's
// owner that has a live anchor in U1's DM (D1), ts hpTS(n) for the run homeUUID(n).
func hpLinkEnv(t *testing.T, data HomeData, opts ...func(*hpOpts)) *hpEnv {
	t.Helper()
	e := newHPEnv(t, append([]func(*hpOpts){withVerifier()}, opts...)...)
	for _, id := range homeRowRuns(data) {
		e.store.addRun(id, hpA, "issue")
		e.store.setAnchor(id, "D1", hpTS(runNumber(id)))
	}
	e.src.set(hpA, data)
	return e
}

// runNumber is n of homeUUID(n).
func runNumber(id uuid.UUID) int {
	var n int
	_, _ = fmt.Sscanf(id.String(), "00000000-0000-4000-8000-%012d", &n)
	return n
}

// hpWith is the fingerprint of data rendered with the given thread links.
func hpWith(d HomeData, links map[uuid.UUID]string) string {
	return homeFingerprint(homeBlocks(d, homeBase, links))
}

// threadButtons counts the "Open thread" buttons of the view Slack shows U1.
func (e *hpEnv) threadButtons(slackID string) int {
	return strings.Count(e.slack.shown()[hpKey(e.slack.key, slackID)].content, "Open thread")
}

// later is a trigger at least homeSpacing after the last one: an open that carries the hash Slack
// shows, so it is an ordinary refresh.
func (e *hpEnv) later(slackID string) {
	e.advance(homeSpacing)
	e.open(slackID, e.slack.hash(slackID))
	e.drain()
}

// ---- the tests ---------------------------------------------------------------------------------

// Web link until cached, the thread link once cached for the live anchor, the web link again after a
// re-anchor (the PRD's permalink test). The fill never forces a republish.
func TestHomeLinks_WebLinkUntilCachedThenThreadLinkThenWebAgainAfterTheAnchorMoves(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	e := hpLinkEnv(t, data)

	e.open("U1", "")
	e.drain()
	pops := e.slack.populated("U1")
	if len(pops) != 1 || pops[0].fp != hpFP(data) {
		t.Fatalf("the first publish must carry the web link: the live, verified anchor has no cached permalink yet: %+v", pops)
	}
	calls := e.slack.permalinkCalls()
	if len(calls) != 1 || calls[0].channel != "D1" || calls[0].ts != hpTS(5) || calls[0].prio != PriorityTelemetry {
		t.Fatalf("one Telemetry chat.getPermalink for the anchor must follow the publish: %+v", calls)
	}
	if len(e.slack.populated("U1")) != 1 {
		t.Fatal("a fill must not force a republish")
	}

	url := hpPermalink("D1", hpTS(5))
	e.later("U1")
	pops = e.slack.populated("U1")
	if len(pops) != 2 || pops[1].fp != hpWith(data, map[uuid.UUID]string{run: url}) {
		t.Fatalf("the next publish must carry the thread link once the permalink is cached: %+v", pops)
	}
	if e.threadButtons("U1") != 1 || !strings.Contains(e.slack.shown()[hpKey(hpInstall, "U1")].content, url) {
		t.Error("the view must carry the cached permalink on an Open thread button")
	}
	if got := len(e.slack.permalinkCalls()); got != 1 {
		t.Errorf("%d chat.getPermalink calls: a cached permalink is not asked for again", got)
	}

	// The run is re-anchored (a relink): the old permalink is evicted, the run is marked, and the
	// row goes back to the web link until the new anchor's permalink is cached.
	e.store.setAnchor(run, "D1", hpTS(55))
	e.pub.AnchorMoved(run)
	e.run(homeSpacing + time.Second)
	pops = e.slack.populated("U1")
	if len(pops) != 3 || pops[2].fp != hpFP(data) {
		t.Fatalf("after a re-anchor the row must show the web link again: %+v", pops)
	}
	calls = e.slack.permalinkCalls()
	if len(calls) != 2 || calls[1].ts != hpTS(55) {
		t.Fatalf("the new anchor's permalink must be asked for: %+v", calls)
	}
	e.later("U1")
	if got := e.slack.populated("U1"); len(got) != 4 || got[3].fp != hpWith(data, map[uuid.UUID]string{run: hpPermalink("D1", hpTS(55))}) {
		t.Errorf("the new anchor's thread link must follow: %+v", got)
	}
}

// 15 uncached rows: exactly 10 chat.getPermalink calls per publish, in render order, and the next
// publish asks for the rest.
func TestHomeLinks_FifteenUncachedRowsFillExactlyTenPerPublish(t *testing.T) {
	var decisions, runs []apitypes.RunListItemDTO
	for i := 1; i <= 8; i++ {
		g := homeGate(i, 1)
		decisions, runs = append(decisions, g), append(runs, g)
	}
	for i := 9; i <= 15; i++ {
		runs = append(runs, homeLive(i, 40))
	}
	data := HomeData{Decisions: decisions, Runs: runs, Usage: homeUsage(), ReadAt: homeRead}
	e := hpLinkEnv(t, data)

	e.open("U1", "")
	e.drain()
	calls := e.slack.permalinkCalls()
	if len(calls) != 10 {
		t.Fatalf("%d chat.getPermalink calls for 15 uncached rows, want exactly 10", len(calls))
	}
	// Render order: the decisions oldest wait first (8 down to 1), then the running runs newest first.
	for i, run := range []int{8, 7, 6, 5, 4, 3, 2, 1, 9, 10} {
		if calls[i].ts != hpTS(run) {
			t.Errorf("call %d asked for %s, want the rows in render order (%s)", i, calls[i].ts, hpTS(run))
		}
	}
	if e.threadButtons("U1") != 0 {
		t.Error("the first publish carries no thread link")
	}

	e.later("U1")
	if got := e.threadButtons("U1"); got != 10 {
		t.Errorf("%d thread links on the second publish, want the 10 cached ones", got)
	}
	if got := len(e.slack.permalinkCalls()); got != 15 {
		t.Errorf("%d calls after the second publish, want 15: it asks for the 5 that are left", got)
	}
	e.later("U1")
	if got := e.threadButtons("U1"); got != 15 {
		t.Errorf("%d thread links on the third publish, want all 15", got)
	}
	if got := len(e.slack.permalinkCalls()); got != 15 {
		t.Errorf("%d calls after the third publish, want no more", got)
	}
}

// A 429 or a denied admission on a fill defers it to the budget's wake: no call before it, no spin.
func TestHomeLinks_RateLimitedOrDeniedFillWaitsForTheBudgetWake(t *testing.T) {
	for name, setup := range map[string]func(e *hpEnv){
		"a 429": func(e *hpEnv) { e.slack.permaRule(anyPerma, perma429, 1, 30*time.Second) },
		"an exhausted bucket": func(e *hpEnv) {
			for e.budget.Admit(MethodChatGetPermalink, PriorityDecision) {
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := hpLinkEnv(t, hpData(5))
			setup(e)
			e.open("U1", "")
			e.drain()
			before := len(e.slack.permalinkCalls())
			if before > 1 {
				t.Fatalf("%d chat.getPermalink calls before the wake", before)
			}
			wake, ok := e.pub.nextWake()
			want := e.budget.NextAdmit(MethodChatGetPermalink, PriorityTelemetry).Add(time.Millisecond)
			if !ok || !wake.Equal(want) {
				t.Fatalf("the fill must wake at the budget's next admission (%v), got %v (pending %v)", want, wake, ok)
			}
			wakes := e.runWakes(time.Minute)
			if wakes > 4 {
				t.Errorf("%d wakes in a minute: the deferred fill is spinning", wakes)
			}
			calls := e.slack.permalinkCalls()
			last := calls[len(calls)-1]
			if last.outcome != "ok" || last.at.Before(wake) {
				t.Errorf("the fill must succeed at its wake (%v), not before: %+v", wake, calls)
			}
			if e.slack.permaDenied != 0 {
				t.Errorf("the publisher asked the poster %d times while the bucket was closed: the pre-check must not spend a call", e.slack.permaDenied)
			}
		})
	}
}

// Anything that is not the owner's verified DM, or a live anchor in it, keeps the web link even when
// the cache holds the permalink.
func TestHomeLinks_OnlyAVerifiedDMsLiveAnchorGetsThePermalink(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	cases := map[string]func(e *hpEnv){
		"the verified DM is another Slack id": func(e *hpEnv) { e.verifier.set(hpA, "D1", "U9", VerdictMatch) },
		"the anchor is in another channel":    func(e *hpEnv) { e.store.setAnchor(run, "D9", hpTS(5)) },
		"the owner is undeliverable":          func(e *hpEnv) { e.verifier.set(hpA, "", "", VerdictUndeliverable) },
		"the verdict is unknown":              func(e *hpEnv) { e.verifier.set(hpA, "", "", VerdictUnknown) },
		"the DM is not the anchor's":          func(e *hpEnv) { e.verifier.set(hpA, "D7", "U1", VerdictMatch) },
		"the anchor is invalidated":           func(e *hpEnv) { e.store.invalidateAnchor(run) },
		"the run has no anchor":               func(e *hpEnv) { e.store.dropAnchor(run) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := hpLinkEnv(t, data)
			e.open("U1", "")
			e.drain()
			e.later("U1")
			url := hpPermalink("D1", hpTS(5))
			pops := e.slack.populated("U1")
			if len(pops) != 2 || pops[1].fp != hpWith(data, map[uuid.UUID]string{run: url}) {
				t.Fatalf("setup: the thread link was not published: %+v", pops)
			}
			calls := len(e.slack.permalinkCalls())

			mutate(e)
			e.later("U1")
			pops = e.slack.populated("U1")
			if len(pops) != 3 || pops[2].fp != hpFP(data) {
				t.Fatalf("the row must fall back to the web link: %+v", pops)
			}
			if got := len(e.slack.permalinkCalls()); got != calls {
				t.Errorf("%d new chat.getPermalink calls for an anchor that is not the verified DM's", got-calls)
			}
		})
	}
}

// The links are read before the fence and nothing reads the link or the database between the fence
// and the send: an anchor invalidated in that gap still publishes the thread link (it is S's own DM),
// and the next publish no longer has it.
func TestHomeLinks_NothingIsReadBetweenTheFenceAndTheSend(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	e := hpLinkEnv(t, data)
	e.open("U1", "")
	e.drain()

	var atFence, atSend [3]int
	count := func() [3]int {
		return [3]int{e.store.count("ListSlackHomeAnchors"), e.store.count("ResolveSlackHomeLink"), e.verifier.count()}
	}
	e.store.afterUpsert = func(string) {
		atFence = count()
		e.store.invalidateAnchor(run) // the anchor is invalidated after the links were computed
	}
	prior := e.slack.onCall
	e.slack.onCall = func(c hpCall) {
		prior(c)
		if c.populated {
			atSend = count()
		}
	}
	e.later("U1")
	e.store.afterUpsert = nil

	pops := e.slack.populated("U1")
	url := hpPermalink("D1", hpTS(5))
	if len(pops) != 2 || pops[1].fp != hpWith(data, map[uuid.UUID]string{run: url}) {
		t.Fatalf("the publish must carry the thread link computed before the fence: %+v", pops)
	}
	if atFence != atSend {
		t.Errorf("link, anchor or verifier reads between the fence and the send: %v at the fence, %v at the send", atFence, atSend)
	}
	e.later("U1")
	if got := e.slack.populated("U1"); len(got) != 3 || got[2].fp != hpFP(data) {
		t.Errorf("the next publish must no longer link an invalidated anchor: %+v", got)
	}
}

// A permalink that is not a plain https link, or that the secret scrub or the log redaction would
// change, is discarded: the row keeps its web link and the same permalink is not asked for again.
func TestHomeLinks_HostilePermalinksAreDiscarded(t *testing.T) {
	// Assembled from pieces: a complete token-shaped literal must not sit in the source.
	token := "xoxb-" + "1234567890123-" + "1234567890123-" + "abcdefghijklmnopqrstuvwx"
	cases := map[string]string{ //nolint:gosec // G101: hostile URL fixtures (userinfo, a ticket query), not credentials
		"http":              "http://acme.slack.com/archives/D1/p1700000000000005",
		"a credential":      "https://acme.slack.com/archives/D1/p1700000000000005?ticket=abc123",
		"a token":           "https://acme.slack.com/archives/D1/p1700000000000005?t=" + token,
		"a pipe":            "https://acme.slack.com/archives/D1/p1700000000000005|click",
		"user info":         "https://user:pw@acme.slack.com/archives/D1/p1700000000000005",
		"an angle bracket":  "https://acme.slack.com/archives/D1/p1700000000000005>",
		"whitespace":        "https://acme.slack.com/archives/D1/p17000 00000000005",
		"too long":          "https://acme.slack.com/" + strings.Repeat("a", 2100),
		"another scheme":    "javascript://acme.slack.com/%0Aalert(1)",
		"no host":           "https:///archives/D1/p1700000000000005",
		"an empty result":   "",
		"a control byte":    "https://acme.slack.com/archives/\x01D1",
		"a zero-width char": "https://acme.slack.com/archives/" + "\u200b" + "D1",
	}
	if ScrubSecrets(token) == token {
		t.Fatal("the fixture token is not one the scrub recognises")
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			data := hpData(5)
			e := hpLinkEnv(t, data)
			e.slack.permalink = func(string, string) string { return bad }
			e.open("U1", "")
			e.drain()
			if got := len(e.slack.permalinkCalls()); got != 1 {
				t.Fatalf("%d chat.getPermalink calls, want 1", got)
			}
			if e.pub.pm.size() != 0 {
				t.Fatalf("the hostile permalink %q was cached", bad)
			}
			e.later("U1")
			e.later("U1")
			for _, c := range e.slack.populated("U1") {
				if c.fp != hpFP(data) {
					t.Errorf("a publish carried something other than the web link: %+v", c)
				}
			}
			if got := len(e.slack.permalinkCalls()); got != 1 {
				t.Errorf("%d calls: a refused permalink must not be asked for again at once", got)
			}
			if n := e.threadButtons("U1"); n != 0 {
				t.Errorf("%d thread buttons", n)
			}
		})
	}
}

// An anchor move while the permalink call is in flight: the result is the old anchor's and must not
// be stored.
func TestHomeLinks_AnEpochBumpDuringAFillDiscardsTheResult(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	e := hpLinkEnv(t, data)
	e.slack.onPermalink = func(hpPermalinkCall) {
		e.slack.mu.Lock()
		e.slack.onPermalink = nil // once
		e.slack.mu.Unlock()
		e.store.setAnchor(run, "D1", hpTS(55))
		e.pub.AnchorMoved(run)
	}
	e.open("U1", "")
	e.drain()
	if got := e.slack.permalinkCalls(); len(got) != 1 || got[0].ts != hpTS(5) {
		t.Fatalf("setup: %+v", got)
	}
	if e.pub.pm.size() != 0 {
		t.Fatal("a permalink fetched for an anchor that moved meanwhile was cached")
	}
	// The anchor move also marked the run: the change publish carries the web link, and its own fill
	// asks for the NEW anchor.
	e.run(homeSpacing + time.Second)
	calls := e.slack.permalinkCalls()
	if len(calls) != 2 || calls[1].ts != hpTS(55) {
		t.Fatalf("the new anchor's permalink must be asked for next: %+v", calls)
	}
	e.later("U1")
	if got := e.slack.populated("U1"); got[len(got)-1].fp != hpWith(data, map[uuid.UUID]string{run: hpPermalink("D1", hpTS(55))}) {
		t.Error("only the new anchor's permalink may be linked")
	}
}

// prodPermalinkAPI is the fake workspace with chat.getPermalink answered by the PRODUCTION poster, so a
// fill meets the errors slack-go really returns.
type prodPermalinkAPI struct {
	*hpSlack
	poster *slackPoster
	client *homeClient
}

func (a prodPermalinkAPI) GetPermalink(ctx context.Context, _ *homeClient, channel, ts string) (string, error) {
	return a.poster.GetPermalink(ctx, a.client, channel, ts)
}

// chat.getPermalink is a GET whose query string carries the channel and the message timestamp, and
// slack-go reports a transport failure (a refused connection, a timeout) as a *url.Error whose text
// repeats that URL. The Debug line a failed fill writes must name neither.
func TestHomeLinks_ATransportErrorOfAFillLogsNeitherTheChannelNorTheTimestamp(t *testing.T) {
	data := hpData(5)
	e := hpLinkEnv(t, data)
	srv := httptest.NewServer(http.NotFoundHandler())
	apiURL := srv.URL
	srv.Close() // every call now fails at the transport
	poster := NewPoster(func(context.Context) (string, error) { return "xoxb-home-a", nil }, &http.Client{Timeout: 5 * time.Second}, e.budget).(*slackPoster)
	poster.apiURL = apiURL
	pub, err := newHomePublisher(e.cfg, prodPermalinkAPI{hpSlack: e.slack, poster: poster, client: &homeClient{api: poster.newClient("xoxb-home-a")}})
	if err != nil {
		t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = pub

	e.open("U1", "")
	e.drain()

	logs := e.logs.String()
	if !strings.Contains(logs, "home permalink not available") {
		t.Fatalf("setup: the failed fill was not logged: %s", logs)
	}
	for _, line := range strings.Split(logs, "\n") {
		for _, leaked := range []string{"channel=", "message_ts", hpTS(5), "chat.getPermalink?"} {
			if strings.Contains(line, leaked) {
				t.Errorf("a log line of a failed fill carries %q: %s", leaked, line)
			}
		}
	}
	if len(e.slack.populated("U1")) != 1 {
		t.Errorf("a failed fill must not touch the view: %+v", e.slack.populated("U1"))
	}
}

// A clear queued while a fill is running is served before the fill's next call.
func TestHomeLinks_AQueuedClearRunsBeforeTheNextFillCall(t *testing.T) {
	var runs []apitypes.RunListItemDTO
	for i := 1; i <= 6; i++ {
		runs = append(runs, homeLive(i, 40))
	}
	data := HomeData{Runs: runs, Usage: homeUsage(), ReadAt: homeRead}
	e := hpLinkEnv(t, data)
	e.open("U2", "") // a second Home, whose link will end during the fill
	e.drain()
	e.slack.onPermalink = func(c hpPermalinkCall) {
		if c.ts == hpTS(3) { // inside the third call
			e.store.unlink("U2")
			e.pub.LinkChanged([]string{"U2"}, hpB)
		}
	}
	e.open("U1", "")
	e.drain()

	calls := e.slack.permalinkCalls()
	if len(calls) != 6 {
		t.Fatalf("%d fill calls, want all 6", len(calls))
	}
	empties := e.slack.empties("U2")
	clr := empties[len(empties)-1]
	if clr.kind != "link" {
		t.Fatalf("the hook clear did not go out: %+v", empties)
	}
	if calls[2].ord >= clr.ord || clr.ord >= calls[3].ord {
		t.Errorf("the clear (call %d) must run between fill call 3 (%d) and fill call 4 (%d)", clr.ord, calls[2].ord, calls[3].ord)
	}
}

// The anchors asked for are exactly the rows the view renders (each section's first ten), and every
// one of those rows can carry its thread link.
func TestHomeLinks_OnlyTheRenderedRowsAreLookedUp(t *testing.T) {
	var decisions, runs []apitypes.RunListItemDTO
	for i := 1; i <= 12; i++ {
		g := homeGate(i, 1)
		decisions, runs = append(decisions, g), append(runs, g)
	}
	for i := 13; i <= 24; i++ {
		runs = append(runs, homeLive(i, 40))
	}
	for i := 25; i <= 36; i++ {
		runs = append(runs, homeEnded(i, "completed", homeRead.Add(-time.Hour)))
	}
	data := HomeData{Decisions: decisions, Runs: runs, Usage: homeUsage(), ReadAt: homeRead}
	e := hpLinkEnv(t, data)

	e.open("U1", "")
	e.drain()
	if len(e.store.anchorQuery) != 1 {
		t.Fatalf("%d anchor reads for one publish, want one", len(e.store.anchorQuery))
	}
	asked := map[string]bool{}
	for _, id := range e.store.anchorQuery[0] {
		asked[id.String()] = true
	}
	shown := map[string]bool{}
	for _, m := range regexpRunID.FindAllStringSubmatch(e.slack.shown()[hpKey(hpInstall, "U1")].content, -1) {
		shown[m[1]] = true
	}
	if len(shown) != 30 || len(asked) != 30 || len(e.store.anchorQuery[0]) != 30 {
		t.Fatalf("the view has %d rows and %d anchors were asked for (%d ids): want 30 each", len(shown), len(asked), len(e.store.anchorQuery[0]))
	}
	for id := range shown {
		if !asked[id] {
			t.Errorf("row %s was rendered but its anchor was not asked for", id)
		}
	}

	for i := 0; i < 6 && e.threadButtons("U1") < 30; i++ {
		e.later("U1")
	}
	content := e.slack.shown()[hpKey(hpInstall, "U1")].content
	if got := strings.Count(content, "Open thread"); got != 30 {
		t.Errorf("%d rows carry a thread link, want all 30", got)
	}
	if got := strings.Count(content, "Open in uzi"); got != 0 {
		t.Errorf("%d rows still carry the web link", got)
	}
}

// An installation change drops the cache: it is keyed by the installation, so nothing cached under
// the old one may serve the new one.
func TestHomeLinks_AnInstallationChangeEmptiesTheCache(t *testing.T) {
	run, data := homeUUID(5), hpData(5)
	e := hpLinkEnv(t, data)
	e.open("U1", "")
	e.drain()
	e.later("U1")
	oldKey := permKey{install: hpInstall, run: run, channel: "D1", ts: hpTS(5)}
	if _, ok := e.pub.pm.get(oldKey); !ok || e.pub.pm.size() != 1 {
		t.Fatal("setup: the permalink is not cached")
	}

	const other = "E2|T2|A2"
	e.slack.setKey(other)
	e.pub.OpenedBy("U1", "", other, e.clock.at())
	e.drain()
	if _, ok := e.pub.pm.get(oldKey); ok {
		t.Error("a permalink cached under the old installation survived the change")
	}
	pops := e.slack.populated("U1")
	if last := pops[len(pops)-1]; last.install != other || last.fp != hpFP(data) {
		t.Errorf("the first publish under the new installation must carry the web link: %+v", last)
	}
	if _, ok := e.pub.pm.get(permKey{install: other, run: run, channel: "D1", ts: hpTS(5)}); !ok {
		t.Error("the fill after the publish must cache the permalink under the new installation")
	}
}

// A fill queued under one installation is dropped when it runs under another: its anchors belong to
// the first installation's DMs, so Slack is asked for nothing and nothing is stored under the second.
func TestHomeLinks_AFillQueuedUnderAnotherInstallationAsksSlackForNothing(t *testing.T) {
	e := hpLinkEnv(t, hpData(5))
	e.slack.permaRule(anyPerma, perma429, 1, 30*time.Second) // the first call is refused: the fill waits for the budget
	e.open("U1", "")
	e.drain()
	if got := len(e.slack.permalinkCalls()); got != 1 || e.pub.fills.size() != 1 {
		t.Fatalf("setup: %d chat.getPermalink calls and %d pending fills, want the refused call and its fill waiting", got, e.pub.fills.size())
	}

	e.slack.setKey("E2|T2|A2") // the bot token now belongs to another installation
	e.run(time.Minute)

	if calls := e.slack.permalinkCalls(); len(calls) != 1 {
		t.Errorf("%d chat.getPermalink calls after the installation changed, want only the refused one: %+v", len(calls), calls)
	}
	if e.pub.fills.size() != 0 {
		t.Errorf("%d fills still pending: the old installation's fill was neither run nor dropped", e.pub.fills.size())
	}
	if e.pub.pm.size() != 0 {
		t.Errorf("%d permalinks cached for an installation that never asked", e.pub.pm.size())
	}
}

// The cache is bounded, evicts the oldest entry, and an anchor move drops that run's entries.
func TestHomeLinks_TheCacheIsBoundedAndEvictsAnAnchorsEntries(t *testing.T) {
	c := newHomePermalinks()
	key := func(n int) permKey {
		return permKey{install: hpInstall, run: homeUUID(n), channel: "D1", ts: hpTS(n)}
	}
	for n := 1; n <= homePermalinkCap+1; n++ {
		if !c.put(key(n), fmt.Sprintf("https://acme.slack.com/p%d", n), c.epoch(homeUUID(n))) {
			t.Fatalf("put %d refused", n)
		}
	}
	if c.size() != homePermalinkCap {
		t.Fatalf("%d entries, want the cap %d", c.size(), homePermalinkCap)
	}
	if _, ok := c.get(key(1)); ok {
		t.Error("the oldest entry was not the one evicted")
	}
	if _, ok := c.get(key(homePermalinkCap + 1)); !ok {
		t.Error("the newest entry is missing")
	}
	c.moved(homeUUID(7))
	if _, ok := c.get(key(7)); ok {
		t.Error("an anchor move left the run's entry in the cache")
	}
	if c.put(key(7), "https://acme.slack.com/late", 0) {
		t.Error("a result queued before the move was stored after it")
	}
}
