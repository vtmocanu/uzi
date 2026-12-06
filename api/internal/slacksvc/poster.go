package slacksvc

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slack-go/slack"
)

// ErrSlackNotSent marks a Poster failure raised before any request reached Slack, so the call
// provably changed nothing there. Only the card writer's edit path relies on it (see
// classifyCardEdit); the other Poster calls return their errors unwrapped.
var ErrSlackNotSent = errors.New("slack: request not sent")

// ErrSlackBotTokenNotConfigured is what a production poster call that needs the bot token returns
// when none is set (the default state of a fresh install). It is not a fault: the App Home publisher
// tells it apart (errors.Is) from a failing Slack or settings read, so an install with no token
// stays quiet.
var ErrSlackBotTokenNotConfigured = errors.New("slack: bot token not configured")

// slackPoster is the production Poster: it builds a bot-token Web API client per
// call from the CURRENT token (settings.SlackBotToken) so a hot token rotation is
// picked up mid-run, bounded by the shared Slack HTTP client.
type slackPoster struct {
	botToken func(context.Context) (string, error)
	client   *http.Client
	apiURL   string       // "" = real Slack (set by tests)
	budget   *SlackBudget // chat.update, views.publish and chat.getPermalink admission, and the chat.postMessage hold/pacer; nil = unlimited

	// schedOnce builds sched, the HTTP client PostScheduled alone uses (newScheduledHTTPClient).
	schedOnce sync.Once
	sched     *http.Client

	// installKeys caches the resolved installation key per bot-token digest (InstallClient in
	// home_poster.go). Guarded by installMu.
	installMu   sync.Mutex
	installKeys map[[sha256.Size]byte]string
	// installWait holds, per bot-token digest, the instant before which InstallClient makes no
	// discovery call because Slack rate limited the last one (its Retry-After). Guarded by
	// installMu. It has no capacity bound: every insert prunes expired entries and a lookup
	// deletes the expired entry it finds, so an unexpired deadline is never evicted.
	installWait map[[sha256.Size]byte]time.Time

	now func() time.Time // nil = time.Now (set by tests)
}

// clock is the poster's current time.
func (p *slackPoster) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// ScheduledPoster is the optional Poster capability the scheduler (quiet-hours summaries, the daily
// digest, decision re-posts) discovers by type assertion; it is deliberately not part of Poster.
type ScheduledPoster interface {
	// ScheduledReady reports, consuming and recording nothing, whether n scheduled posts to channel
	// at prio would be paced without a refusal now, and when they would be (SlackBudget.ScheduledReady).
	ScheduledReady(channel string, prio Priority, n int) (bool, time.Time)
	// ScheduledNotBefore is the earliest instant the next scheduled post to channel may start (zero:
	// none pending). The scheduler waits it out before it commits to a send, so the in-poster wait
	// is normally zero (SlackBudget.ScheduledNotBefore).
	ScheduledNotBefore(channel string) time.Time
	// PostScheduled posts one top-level Block Kit message to channel under the call-time pacer and
	// the scheduled transport. A failure is a *SendError (definite or ambiguous); a pacer refusal is
	// also errors.Is ErrScheduledPaceRefused and made no request.
	PostScheduled(ctx context.Context, channel, fallback string, blocks []slack.Block) (ts string, err error)
}

var _ ScheduledPoster = (*slackPoster)(nil)

// scheduledPostTimeout is the deadline of one PostScheduled call (token read, pacing and request).
const scheduledPostTimeout = 30 * time.Second

// NewPoster builds the production Poster. botToken reads the current bot token;
// client bounds the outbound calls (SlackHTTPTimeout). budget gates chat.update (Update and
// UpdateBlocks), views.publish and chat.getPermalink (the App Home calls, kept off the Poster
// interface: see home_poster.go) at the priority carried by WithSlackPriority; nil means unlimited.
func NewPoster(botToken func(context.Context) (string, error), client *http.Client, budget *SlackBudget) Poster {
	return &slackPoster{botToken: botToken, client: client, budget: budget}
}

func (p *slackPoster) api(ctx context.Context) (*slack.Client, error) {
	return p.apiWith(ctx, p.client)
}

// apiWith is api over the given HTTP client (nil = slack-go's default).
func (p *slackPoster) apiWith(ctx context.Context, hc *http.Client) (*slack.Client, error) {
	tok, err := p.token(ctx)
	if err != nil {
		return nil, err
	}
	return p.newClientWith(tok, hc), nil
}

// token reads the CURRENT bot token (one read per call), refusing an unset one.
func (p *slackPoster) token(ctx context.Context) (string, error) {
	tok, err := p.botToken(ctx)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", ErrSlackBotTokenNotConfigured
	}
	return tok, nil
}

// newClient builds a Web API client for tok on the poster's HTTP client and API URL.
func (p *slackPoster) newClient(tok string) *slack.Client {
	return p.newClientWith(tok, p.client)
}

// newClientWith is newClient over the given HTTP client (nil = slack-go's default).
func (p *slackPoster) newClientWith(tok string, hc *http.Client) *slack.Client {
	opts := []slack.Option{}
	if hc != nil {
		opts = append(opts, slack.OptionHTTPClient(hc))
	}
	if p.apiURL != "" {
		base := p.apiURL
		if !strings.HasSuffix(base, "/") {
			base += "/"
		}
		opts = append(opts, slack.OptionAPIURL(base))
	}
	return slack.New(tok, opts...)
}

// NextAdmission is when the chat.update budget next admits a write at prio (zero: unlimited).
func (p *slackPoster) NextAdmission(method string, prio Priority) time.Time {
	return p.budget.NextAdmit(method, prio)
}

func (p *slackPoster) OpenDM(ctx context.Context, slackUserID string) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	ch, _, _, err := c.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: []string{slackUserID}})
	if err != nil {
		return "", err
	}
	return ch.ID, nil
}

func (p *slackPoster) Post(ctx context.Context, channelID, threadTS, text string) (ts string, err error) {
	defer func() { notePacedPost(ctx, err) }()
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	opts := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	return p.postMessage(ctx, c, channelID, opts)
}

// postMessage is the one chat.postMessage call of Post and PostBlocks. Its result feeds the
// method's Retry-After hold (hold-only registration: nothing is gated or counted), and under a
// context marked by WithScheduledPacing the call runs inside the call-time pacer, which sits here,
// after api has read the token and built the client, immediately before the Slack request. An
// unmarked context posts exactly as it always did.
func (p *slackPoster) postMessage(ctx context.Context, c *slack.Client, channelID string, opts []slack.MsgOption) (string, error) {
	var ts string
	send := func() error {
		var err error
		_, ts, err = c.PostMessageContext(ctx, channelID, opts...)
		p.budget.Observe(MethodChatPostMessage, err)
		return err
	}
	if !scheduledPacingMarked(ctx) {
		err := send()
		return ts, err
	}
	err := p.budget.paceCall(ctx, channelID, slackPriority(ctx), send)
	return ts, err
}

func (p *slackPoster) Update(ctx context.Context, channelID, ts, text string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	if !p.budget.Admit(MethodChatUpdate, slackPriority(ctx)) {
		return ErrSlackBudgetDenied
	}
	_, _, _, err = c.UpdateMessageContext(ctx, channelID, ts, slack.MsgOptionText(text, false))
	p.budget.Observe(MethodChatUpdate, err)
	return err
}

func (p *slackPoster) PostBlocks(ctx context.Context, channelID, threadTS, fallbackText string, blocks []slack.Block) (ts string, err error) {
	defer func() { notePacedPost(ctx, err) }()
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	return p.postBlocks(ctx, c, channelID, threadTS, fallbackText, blocks, false)
}

// errEmptyBroadcastThread is what PostThreadBroadcast returns for an empty threadTS: a broadcast
// needs a thread to reply to, and the call is refused before any request or paced-slot mark.
var errEmptyBroadcastThread = errors.New("slack: thread broadcast needs a thread_ts")

// PostThreadBroadcast posts a thread reply with reply_broadcast=true (#5022).
func (p *slackPoster) PostThreadBroadcast(ctx context.Context, channelID, threadTS, fallbackText string, blocks []slack.Block) (ts string, err error) {
	if threadTS == "" {
		return "", errEmptyBroadcastThread
	}
	defer func() { notePacedPost(ctx, err) }()
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	return p.postBlocks(ctx, c, channelID, threadTS, fallbackText, blocks, true)
}

func (p *slackPoster) postBlocks(ctx context.Context, c *slack.Client, channelID, threadTS, fallbackText string, blocks []slack.Block, broadcast bool) (string, error) {
	// fallbackText is the plain-text fallback (notifications, no-blocks clients);
	// the blocks carry the actual buttons.
	opts := []slack.MsgOption{slack.MsgOptionText(fallbackText, false), slack.MsgOptionBlocks(blocks...)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	if broadcast {
		opts = append(opts, slack.MsgOptionBroadcast())
	}
	return p.postMessage(ctx, c, channelID, opts)
}

// UpdateBlocks edits a message in place. A failure to get the bot client (the bot token cannot be
// read or is unset) wraps ErrSlackNotSent with its cause kept, and the admission budget's refusal
// is ErrSlackBudgetDenied, so a caller can tell those edits Slack never saw from one whose outcome
// is unknown (a timeout, a 5xx, a dropped connection). A failure slack-go raises while building
// its request is returned as it is, not wrapped: classifyCardEdit reads it as unknown, the safe
// side (the root is tainted and a later forced redraw edits it again).
func (p *slackPoster) UpdateBlocks(ctx context.Context, channelID, ts, fallbackText string, blocks []slack.Block) error {
	c, err := p.api(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSlackNotSent, err)
	}
	if !p.budget.Admit(MethodChatUpdate, slackPriority(ctx)) {
		return ErrSlackBudgetDenied
	}
	_, _, _, err = c.UpdateMessageContext(ctx, channelID, ts,
		slack.MsgOptionText(fallbackText, false), slack.MsgOptionBlocks(blocks...))
	p.budget.Observe(MethodChatUpdate, err)
	return err
}

func (p *slackPoster) PostEphemeral(ctx context.Context, channelID, userID, text string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	_, err = c.PostEphemeralContext(ctx, channelID, userID, slack.MsgOptionText(text, false))
	return err
}

// OpenView opens a modal against a trigger_id (views.open). It is deliberately not
// part of the Poster interface; the interactive path reaches it through ViewOpener.
func (p *slackPoster) OpenView(ctx context.Context, triggerID string, view slack.ModalViewRequest) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	_, err = c.OpenViewContext(ctx, triggerID, view)
	return err
}

func (p *slackPoster) AddReaction(ctx context.Context, channelID, ts, emoji string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	return c.AddReactionContext(ctx, emoji, slack.NewRefToMessage(channelID, ts))
}

func (p *slackPoster) DeleteMessage(ctx context.Context, channelID, ts string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	_, _, err = c.DeleteMessageContext(ctx, channelID, ts)
	return err
}

func (p *slackPoster) LookupUserByEmail(ctx context.Context, email string) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	u, err := c.GetUserByEmailContext(ctx, email)
	if err != nil {
		return "", err
	}
	return u.ID, nil
}

// ScheduledReady is SlackBudget.ScheduledReady for this poster's budget.
func (p *slackPoster) ScheduledReady(channel string, prio Priority, n int) (bool, time.Time) {
	return p.budget.ScheduledReady(channel, prio, n)
}

// ScheduledNotBefore is SlackBudget.ScheduledNotBefore for this poster's budget.
func (p *slackPoster) ScheduledNotBefore(channel string) time.Time {
	return p.budget.ScheduledNotBefore(channel)
}

// PostScheduled posts one Block Kit message for the scheduler: always under the pacer, over the
// scheduled transport (HTTP/1.1 only, redirects not followed), with a 30 s deadline, and with
// WroteRequest and GotFirstResponseByte hooks that record whether any request byte may have left
// the process (either hook suffices; the second does not depend on when the first runs). Every failure
// is returned as a *SendError carrying its classification (sendclass.go); nothing is retried here.
func (p *slackPoster) PostScheduled(ctx context.Context, channel, fallback string, blocks []slack.Block) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, scheduledPostTimeout)
	defer cancel()
	c, err := p.apiWith(ctx, p.scheduledClient())
	if err != nil {
		// The token could not be read (or is not configured): no request exists.
		return "", &SendError{Outcome: SendDefinite, Err: err}
	}
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) }, // any call, whatever its Err
		// Any response byte proves the request reached Slack. net/http may run WroteRequest after
		// the response is already being read, so a failure while reading the answer (a TLS error
		// on the body included) must not depend on that hook: this one runs on the read path
		// before the response is handed back, so it is ordered before the classification.
		GotFirstResponseByte: func() { wrote.Store(true) },
	})
	opts := []slack.MsgOption{slack.MsgOptionText(fallback, false), slack.MsgOptionBlocks(blocks...)}
	var ts string
	err = p.budget.paceCall(ctx, channel, slackPriority(ctx), func() error {
		var perr error
		_, ts, perr = c.PostMessageContext(ctx, channel, opts...)
		p.budget.Observe(MethodChatPostMessage, perr)
		return perr
	})
	if err != nil {
		return "", &SendError{Outcome: classifySend(err, wrote.Load()), Err: err}
	}
	return ts, nil
}

// scheduledClient is the HTTP client PostScheduled uses, built once.
func (p *slackPoster) scheduledClient() *http.Client {
	p.schedOnce.Do(func() {
		var timeout time.Duration
		if p.client != nil {
			timeout = p.client.Timeout
		}
		p.sched = newScheduledHTTPClient(timeout)
	})
	return p.sched
}

// newScheduledHTTPClient builds the client for scheduled sends: the production client's timeout,
// no redirect following (a 3xx comes back as the response, never a second request), and HTTP/1.1
// only, so HTTP/2's replay rules never apply. net/http's own HTTP/1.1 re-send rule
// (persistConn.shouldRetryRequest) retries only on a reused connection and only when nothing was
// written or the request is replayable (GET, HEAD, OPTIONS, TRACE or an Idempotency-Key header); a
// chat.postMessage POST is not replayable. The transport is a clone of http.DefaultTransport (proxy
// and timeouts as everywhere else) with HTTP/2 off in two places, both needed: an empty, non-nil
// TLSNextProto is net/http's documented switch (no h2 handler), but the clone keeps the TLS config
// that http2 configuration gave the default transport, whose NextProtos still offers "h2" in ALPN;
// a server that picked it would then be spoken to in HTTP/1.1 over an h2 connection. So the TLS
// config's NextProtos is exactly ["http/1.1"]. A proxy that answers CONNECT with anything but 200
// fails with a proxyConnectError, which classifySend recognises as a pre-write failure.
func newScheduledHTTPClient(timeout time.Duration) *http.Client {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
		if res.StatusCode != http.StatusOK {
			return &proxyConnectError{status: res.Status}
		}
		return nil
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
