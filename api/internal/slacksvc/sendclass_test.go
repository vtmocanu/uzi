package slacksvc

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

// Send classification (PRD #4850 module 6): what a failed scheduled post means for a re-send. Every
// case runs the real poster's PostScheduled against an httptest server that COUNTS the request
// bodies it received, so "exactly one body" and "zero bodies" are observed, not assumed.

// countingSlack is a stub Slack that counts the request bodies it received before answering.
type countingSlack struct {
	srv    *httptest.Server
	bodies atomic.Int64
	// requests counts every request, bodyless ones included (a followed redirect is a bodyless GET).
	requests atomic.Int64
}

func newCountingSlack(t *testing.T, answer http.HandlerFunc) *countingSlack {
	t.Helper()
	c := &countingSlack{}
	c.srv = httptest.NewServer(c.handler(answer))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *countingSlack) handler(answer http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			c.bodies.Add(1)
		}
		r.Body = io.NopCloser(bytes.NewReader(body)) // the answering handler may read it again
		answer(w, r)
	})
}

func slackAnswers(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

// schedPoster is the production poster aimed at url, on a pacer env whose sleeper advances the
// fake clock.
func schedPoster(t *testing.T, url string) (*slackPoster, *paceEnv) {
	t.Helper()
	e := newPaceEnv()
	p := NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil },
		&http.Client{Timeout: 10 * time.Second}, e.b).(*slackPoster)
	p.apiURL = url
	return p, e
}

func postScheduledOnce(p *slackPoster) (string, error) {
	return p.PostScheduled(context.Background(), "D1", "fallback", []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, "hi", false, false), nil, nil),
	})
}

func TestPostScheduledDeliversAndReturnsTheTimestamp(t *testing.T) {
	var proto atomic.Int64
	var form url.Values
	c := newCountingSlack(t, func(w http.ResponseWriter, r *http.Request) {
		proto.Store(int64(r.ProtoMajor))
		_ = r.ParseForm()
		form = r.PostForm
		slackAnswers(w, `{"ok":true,"channel":"D1","ts":"1700000000.000100"}`)
	})
	p, _ := schedPoster(t, c.srv.URL)
	ts, err := postScheduledOnce(p)
	if err != nil || ts != "1700000000.000100" {
		t.Fatalf("ts=%q err=%v", ts, err)
	}
	if form.Get("channel") != "D1" || form.Get("text") != "fallback" || !strings.Contains(form.Get("blocks"), `"hi"`) {
		t.Fatalf("request form: %v", form)
	}
	if c.bodies.Load() != 1 || proto.Load() != 1 {
		t.Fatalf("bodies=%d proto=%d", c.bodies.Load(), proto.Load())
	}
}

// Failures after the request was written, and the answers that are not a definite refusal, are
// ambiguous: the message may have been accepted, so it is never sent again. Each case saw exactly
// one body, so nothing was re-sent underneath either.
func TestSendAmbiguousFailuresReachSlackExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
	}{
		{"connection dropped after the body was read", func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}},
		{"307 to the same URL", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://"+r.Host+r.URL.RequestURI())
			w.WriteHeader(http.StatusTemporaryRedirect)
		}},
		{"302 to another URL", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://"+r.Host+"/elsewhere")
			w.WriteHeader(http.StatusFound)
		}},
		{"500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }},
		{"502", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }},
		{"503 with an HTML body", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "<html>unavailable</html>")
		}},
		{"200 with a truncated body", func(w http.ResponseWriter, _ *http.Request) {
			slackAnswers(w, `{"ok":tr`)
		}},
		{"200 with a body that is not JSON", func(w http.ResponseWriter, _ *http.Request) {
			slackAnswers(w, `<html>`)
		}},
		{"ok:false internal_error", func(w http.ResponseWriter, _ *http.Request) { slackAnswers(w, `{"ok":false,"error":"internal_error"}`) }},
		{"ok:false fatal_error", func(w http.ResponseWriter, _ *http.Request) { slackAnswers(w, `{"ok":false,"error":"fatal_error"}`) }},
		{"ok:false request_timeout", func(w http.ResponseWriter, _ *http.Request) {
			slackAnswers(w, `{"ok":false,"error":"request_timeout"}`)
		}},
		{"ok:false service_unavailable", func(w http.ResponseWriter, _ *http.Request) {
			slackAnswers(w, `{"ok":false,"error":"service_unavailable"}`)
		}},
		{"ok:false with a code nobody listed", func(w http.ResponseWriter, _ *http.Request) {
			slackAnswers(w, `{"ok":false,"error":"brand_new_code"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCountingSlack(t, tc.answer)
			p, _ := schedPoster(t, c.srv.URL)
			ts, err := postScheduledOnce(p)
			if err == nil || ts != "" {
				t.Fatalf("ts=%q err=%v, want a failure", ts, err)
			}
			if IsDefiniteSendFailure(err) {
				t.Fatalf("classified definite, would be re-sent: %v", err)
			}
			var se *SendError
			if !errors.As(err, &se) || se.Outcome != SendAmbiguous {
				t.Fatalf("err = %#v, want an ambiguous *SendError", err)
			}
			if got := c.bodies.Load(); got != 1 {
				t.Fatalf("server received %d bodies, want exactly 1", got)
			}
			// A followed redirect is a bodyless GET, which the body count cannot see.
			if got := c.requests.Load(); got != 1 {
				t.Fatalf("server received %d requests, want exactly 1 (a redirect was followed)", got)
			}
		})
	}
}

// A timeout is ambiguous: the request was written and the answer never came (the production
// client's timeout, 50ms here, carries over to the scheduled client).
func TestSendTimeoutIsAmbiguous(t *testing.T) {
	release := make(chan struct{})
	c := newCountingSlack(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	p, _ := schedPoster(t, c.srv.URL)
	p.client = &http.Client{Timeout: 50 * time.Millisecond}
	_, err := postScheduledOnce(p)
	if err == nil || IsDefiniteSendFailure(err) {
		t.Fatalf("err = %v, want an ambiguous failure", err)
	}
	if got := c.bodies.Load(); got != 1 {
		t.Fatalf("bodies = %d, want 1", got)
	}
}

// Slack refused outright: definite, with the code that says so.
func TestSendDefiniteSlackAnswers(t *testing.T) {
	for _, code := range []string{
		"rate_limited", "invalid_auth", "account_inactive", "channel_not_found", "not_in_channel",
		"is_archived", "invalid_blocks", "msg_too_long", "no_text", "invalid_arguments",
	} {
		t.Run(code, func(t *testing.T) {
			c := newCountingSlack(t, func(w http.ResponseWriter, _ *http.Request) {
				slackAnswers(w, fmt.Sprintf(`{"ok":false,"error":%q}`, code))
			})
			p, _ := schedPoster(t, c.srv.URL)
			_, err := postScheduledOnce(p)
			var se slack.SlackErrorResponse
			if !errors.As(err, &se) || se.Err != code {
				t.Fatalf("err = %v, want the %s answer", err, code)
			}
			if !IsDefiniteSendFailure(err) {
				t.Fatalf("%s must be definite: %v", code, err)
			}
			if errors.Is(err, ErrScheduledPaceRefused) {
				t.Fatal("a Slack answer is not a pacer refusal")
			}
			if got := c.bodies.Load(); got != 1 {
				t.Fatalf("bodies = %d, want 1", got)
			}
		})
	}
}

// HTTP 429 is definite and holds every later scheduled post: those are refused before any request,
// and the refusal is definite too yet told apart from the 429.
func TestSend429IsDefiniteAndSetsTheHold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		hold   time.Duration
	}{
		{"with Retry-After", "20", 20 * time.Second},
		{"without Retry-After", "", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCountingSlack(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(http.StatusTooManyRequests)
			})
			p, e := schedPoster(t, c.srv.URL)
			_, err := postScheduledOnce(p)
			if err == nil || !IsDefiniteSendFailure(err) || errors.Is(err, ErrScheduledPaceRefused) {
				t.Fatalf("err = %v, want a definite failure that is not a refusal", err)
			}
			if c.bodies.Load() != 1 {
				t.Fatalf("bodies = %d", c.bodies.Load())
			}
			ready, at := p.ScheduledReady("D2", PriorityDecision, 1)
			if ready || !at.Equal(e.c.now().Add(tc.hold)) {
				t.Fatalf("hold: ready=%v at=%v, want held for %v", ready, at, tc.hold)
			}
			_, err = p.PostScheduled(context.Background(), "D2", "x", nil)
			if !errors.Is(err, ErrScheduledPaceRefused) || !IsDefiniteSendFailure(err) {
				t.Fatalf("under the hold: %v, want a definite refusal", err)
			}
			if c.bodies.Load() != 1 {
				t.Fatalf("a refused post reached the server: %d bodies", c.bodies.Load())
			}
		})
	}
}

// A connection that cannot be made: nothing was written, definite, and the dial error is the cause.
func TestSendRefusedConnectionIsDefinite(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens there now
	p, _ := schedPoster(t, "http://"+addr)
	_, err = postScheduledOnce(p)
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		t.Fatalf("err = %v, want a dial error", err)
	}
	if !IsDefiniteSendFailure(err) {
		t.Fatalf("a refused connection is definite: %v", err)
	}
}

// A name that does not resolve: definite (the label is longer than DNS allows, so no query is made).
func TestSendUnresolvableHostIsDefinite(t *testing.T) {
	p, _ := schedPoster(t, "http://"+strings.Repeat("a", 70)+".invalid")
	p.scheduledClient().Transport.(*http.Transport).Proxy = nil
	_, err := postScheduledOnce(p)
	var dns *net.DNSError
	if !errors.As(err, &dns) {
		t.Fatalf("err = %v, want a DNS error", err)
	}
	if !IsDefiniteSendFailure(err) {
		t.Fatalf("an unresolvable host is definite: %v", err)
	}
}

// TLS handshake failures: definite, and nothing reaches the handler.
func TestSendTLSHandshakeFailuresAreDefinite(t *testing.T) {
	t.Run("certificate the client does not trust", func(t *testing.T) {
		var hits atomic.Int64
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
		t.Cleanup(srv.Close)
		p, _ := schedPoster(t, srv.URL) // the test CA is not trusted
		_, err := postScheduledOnce(p)
		if err == nil || !IsDefiniteSendFailure(err) {
			t.Fatalf("err = %v, want a definite handshake failure", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("handler hit %d times", hits.Load())
		}
	})
	t.Run("TLS spoken to a server that does not speak it", func(t *testing.T) {
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		t.Cleanup(srv.Close)
		p, _ := schedPoster(t, "https://"+strings.TrimPrefix(srv.URL, "http://"))
		_, err := postScheduledOnce(p)
		if err == nil || !IsDefiniteSendFailure(err) {
			t.Fatalf("err = %v, want a definite handshake failure", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("handler hit %d times", hits.Load())
		}
	})
}

// A proxy that refuses CONNECT: definite, no request body ever sent.
func TestSendProxyConnectRefusalIsDefinite(t *testing.T) {
	var connects, others atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connects.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		others.Add(1)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := schedPoster(t, "https://slack.example.invalid")
	p.scheduledClient().Transport.(*http.Transport).Proxy = http.ProxyURL(proxyURL)
	_, err = postScheduledOnce(p)
	if err == nil || !IsDefiniteSendFailure(err) {
		t.Fatalf("err = %v, want a definite failure", err)
	}
	if connects.Load() != 1 || others.Load() != 0 {
		t.Fatalf("proxy saw %d CONNECT and %d other requests", connects.Load(), others.Load())
	}
}

// The token cannot be read, or none is configured: no request exists, definite.
func TestSendTokenFailuresAreDefinite(t *testing.T) {
	c := newCountingSlack(t, func(w http.ResponseWriter, _ *http.Request) { slackAnswers(w, `{"ok":true,"ts":"1.2"}`) })
	for name, read := range map[string]func(context.Context) (string, error){
		"read error":   func(context.Context) (string, error) { return "", errors.New("settings unavailable") },
		"empty token":  func(context.Context) (string, error) { return "", nil },
		"context done": func(context.Context) (string, error) { return "", context.Canceled },
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := schedPoster(t, c.srv.URL)
			p.botToken = read
			if _, err := postScheduledOnce(p); err == nil || !IsDefiniteSendFailure(err) || errors.Is(err, ErrScheduledPaceRefused) {
				t.Fatalf("err = %v, want a definite failure that is not a refusal", err)
			}
		})
	}
	if got := c.bodies.Load(); got != 0 {
		t.Fatalf("server received %d bodies", got)
	}
}

// An error nobody recognised, with nothing written, stays ambiguous (the default is never "retry").
func TestSendUnrecognisedErrorWithNothingWrittenIsAmbiguous(t *testing.T) {
	p, _ := schedPoster(t, "http://bad host/")
	_, err := postScheduledOnce(p)
	if err == nil || IsDefiniteSendFailure(err) {
		t.Fatalf("err = %v, want an ambiguous failure", err)
	}
}

// trustTestServer lets p's scheduled transport trust srv's certificate and changes nothing else of
// the TLS config the production transport was built with (so what the test sees is what ships). It
// returns that config.
func trustTestServer(t *testing.T, p *slackPoster, srv *httptest.Server) *tls.Config {
	t.Helper()
	cfg := p.scheduledClient().Transport.(*http.Transport).TLSClientConfig
	if cfg == nil {
		t.Fatal("the scheduled transport has no TLS config")
	}
	cfg.RootCAs = x509.NewCertPool()
	cfg.RootCAs.AddCert(srv.Certificate())
	return cfg
}

// The scheduled transport speaks HTTP/1.1 only: a TLS server that offers h2 still sees 1.1 and a
// request that goes through, because the transport neither offers h2 in ALPN nor can speak it,
// while the stock test client against the same server is on h2 (so the server really would pick
// it). The transport keeps the TLS config it ships with; only the test server's CA is added.
func TestScheduledTransportIsHTTP11Only(t *testing.T) {
	var proto atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(int64(r.ProtoMajor))
		slackAnswers(w, `{"ok":true,"channel":"D1","ts":"1.2"}`)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if proto.Load() != 2 {
		t.Fatalf("control: the server did not negotiate h2 (ProtoMajor %d)", proto.Load())
	}

	p, _ := schedPoster(t, srv.URL)
	cfg := trustTestServer(t, p, srv)
	if slices.Contains(cfg.NextProtos, "h2") {
		t.Fatalf("the scheduled transport offers h2 in ALPN: %v", cfg.NextProtos)
	}
	if _, err := postScheduledOnce(p); err != nil {
		t.Fatal(err)
	}
	if proto.Load() != 1 {
		t.Fatalf("scheduled post arrived as HTTP/%d, want HTTP/1.1", proto.Load())
	}
}

// A failure after the request was written stays ambiguous even when its error looks like a
// pre-write one. The server reads the whole request, then writes bytes that are not a TLS record
// straight to the socket under the TLS layer, so the client fails with a tls.RecordHeaderError, a type
// isPreWriteFailure recognises and calls definite while nothing is known to have been written. Only
// the transport's WroteRequest hook, through the real PostScheduled, makes the outcome ambiguous.
func TestSendFailureAfterTheWriteIsAmbiguousThroughTheRealHook(t *testing.T) {
	var bodies atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			bodies.Add(1)
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.(*tls.Conn).NetConn().Write([]byte("this is not a TLS record"))
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.Copy(io.Discard, conn) // until the client gives up on the connection
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	p, _ := schedPoster(t, srv.URL)
	trustTestServer(t, p, srv)

	_, err := postScheduledOnce(p)
	var rh tls.RecordHeaderError
	if !errors.As(err, &rh) {
		t.Fatalf("err = %v, want a TLS record header error", err)
	}
	if classifySend(err, false) != SendDefinite {
		t.Fatalf("control: with nothing written %v must read as a pre-write failure", err)
	}
	if IsDefiniteSendFailure(err) {
		t.Fatalf("a failure after the request was written was classified definite, would be re-sent: %v", err)
	}
	if bodies.Load() != 1 {
		t.Fatalf("server received %d bodies, want exactly 1", bodies.Load())
	}
}

// PostScheduled always paces, whether or not the context carries the pacing mark, and bounds the
// whole call with its own deadline.
func TestPostScheduledAlwaysPacesAndBoundsItself(t *testing.T) {
	c := newCountingSlack(t, func(w http.ResponseWriter, _ *http.Request) { slackAnswers(w, `{"ok":true,"channel":"D1","ts":"1.2"}`) })
	p, e := schedPoster(t, c.srv.URL)
	var deadline time.Time
	p.botToken = func(ctx context.Context) (string, error) {
		deadline, _ = ctx.Deadline()
		return "xoxb-test", nil
	}
	started := time.Now()
	if _, err := postScheduledOnce(p); err != nil { // a plain context: no pacing mark
		t.Fatal(err)
	}
	if d := deadline.Sub(started); d < 29*time.Second || d > 31*time.Second {
		t.Fatalf("per-call deadline %v from now, want 30s", d)
	}
	if _, err := postScheduledOnce(p); err != nil { // same channel: the pacer waits the 1s gap
		t.Fatal(err)
	}
	if e.sleepCount() != 1 || e.sleeps[0] != time.Second {
		t.Fatalf("sleeps = %v, want one 1s wait for the channel gap", e.sleeps)
	}
	if ready, _ := p.ScheduledReady("another", PriorityDecision, 28); !ready {
		t.Fatal("two calls took more than two window slots")
	}
	if ready, _ := p.ScheduledReady("another", PriorityDecision, 29); ready {
		t.Fatal("the two calls were not stamped")
	}
}

// A pacer refusal is definite, distinguishable from every other definite failure, and made no
// request; a context that ended during the wait also reads as that context's error.
func TestSendPacerRefusalsAreDefiniteAndDistinguishable(t *testing.T) {
	c := newCountingSlack(t, func(w http.ResponseWriter, _ *http.Request) { slackAnswers(w, `{"ok":true,"channel":"D1","ts":"1.2"}`) })
	p, e := schedPoster(t, c.srv.URL)
	p.budget.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 10 * time.Second})
	_, err := postScheduledOnce(p)
	if !errors.Is(err, ErrScheduledPaceRefused) || !IsDefiniteSendFailure(err) {
		t.Fatalf("err = %v", err)
	}
	e.c.advance(10 * time.Second)
	if _, err := postScheduledOnce(p); err != nil {
		t.Fatal(err) // the first real post; D1 is now 1s from free
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.b.sleep = func(context.Context, time.Duration) error { cancel(); return ctx.Err() }
	_, err = p.PostScheduled(ctx, "D1", "x", nil)
	if !errors.Is(err, ErrScheduledPaceRefused) || !errors.Is(err, context.Canceled) || !IsDefiniteSendFailure(err) {
		t.Fatalf("err = %v, want a definite refusal that is also context.Canceled", err)
	}
	if c.bodies.Load() != 1 {
		t.Fatalf("bodies = %d, want only the one real post", c.bodies.Load())
	}
}

// The decision table itself: the same error is definite or ambiguous depending on whether the
// request may have been written.
func TestClassifySendDecisionTable(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	read := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	dns := &net.DNSError{Err: "no such host", Name: "slack.com"}
	wrap := func(err error) error {
		return &url.Error{Op: "Post", URL: "https://slack.com/api/chat.postMessage", Err: err}
	}
	for _, tc := range []struct {
		name  string
		err   error
		wrote bool
		want  SendOutcome
	}{
		{"dial error, nothing written", wrap(dial), false, SendDefinite},
		{"dial error, but a request was written on an earlier attempt", wrap(dial), true, SendAmbiguous},
		{"DNS error, nothing written", wrap(dns), false, SendDefinite},
		{"DNS error after a write", wrap(dns), true, SendAmbiguous},
		{"read error, nothing written", wrap(read), false, SendAmbiguous},
		{"read error after a write", wrap(read), true, SendAmbiguous},
		{"proxy dial, nothing written", wrap(&net.OpError{Op: "proxyconnect", Err: errors.New("refused")}), false, SendDefinite},
		{"TLS handshake error text, nothing written", wrap(errors.New("tls: handshake failure")), false, SendDefinite},
		{"TLS handshake timeout, nothing written", wrap(errors.New("net/http: TLS handshake timeout")), false, SendDefinite},
		{"unrecognised error, nothing written", errors.New("something odd"), false, SendAmbiguous},
		{"deadline, nothing written", wrap(context.DeadlineExceeded), false, SendAmbiguous},
		{"429 with Retry-After after a write", &slack.RateLimitedError{RetryAfter: time.Second}, true, SendDefinite},
		{"wrapped 429", fmt.Errorf("post: %w", &slack.RateLimitedError{}), true, SendDefinite},
		{"bare 429 status", slack.StatusCodeError{Code: 429}, true, SendDefinite},
		{"503 status", slack.StatusCodeError{Code: 503}, true, SendAmbiguous},
		{"307 status", slack.StatusCodeError{Code: 307}, true, SendAmbiguous},
		{"definite code after a write", slack.SlackErrorResponse{Err: "channel_not_found"}, true, SendDefinite},
		{"definite code, pointer form", &slack.SlackErrorResponse{Err: "is_archived"}, true, SendDefinite},
		{"internal_error", slack.SlackErrorResponse{Err: "internal_error"}, true, SendAmbiguous},
		{"internal_error, nothing written", slack.SlackErrorResponse{Err: "internal_error"}, false, SendAmbiguous},
		{"pacer refusal", fmt.Errorf("%w: hold", ErrScheduledPaceRefused), false, SendDefinite},
	} {
		if got := classifySend(tc.err, tc.wrote); got != tc.want {
			t.Errorf("%s: outcome %d, want %d", tc.name, got, tc.want)
		}
	}
	if IsDefiniteSendFailure(errors.New("not from PostScheduled")) || IsDefiniteSendFailure(nil) {
		t.Error("an error that is not a *SendError is ambiguous")
	}
}

// lateWriteHookTransport runs the real scheduled transport but never delivers the WroteRequest
// hook to the caller's trace: net/http may run that hook after the response is already being
// read, so this models the hook arriving after the classification. Every other hook passes through.
type lateWriteHookTransport struct{ next http.RoundTripper }

func (l lateWriteHookTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	trace := *httptrace.ContextClientTrace(req.Context())
	trace.WroteRequest = nil
	// A fresh context: WithClientTrace composes with any trace already in its parent, which would
	// bring the caller's WroteRequest back. The test server bounds the exchange instead of a deadline.
	return l.next.RoundTrip(req.WithContext(httptrace.WithClientTrace(context.Background(), &trace)))
}

// A failure while reading Slack's answer (here a TLS record error in the body, after the status
// line and headers arrived) is ambiguous even when the WroteRequest hook has not run yet: Slack
// answered, so it received the request and may have posted it. Under the write hook alone this
// read as a pre-write TLS failure, definite, and the summary could be sent twice.
func TestSendFailureReadingTheAnswerIsAmbiguousWithoutTheWriteHook(t *testing.T) {
	var bodies atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			bodies.Add(1)
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{\"ok\":")
		_ = buf.Flush()
		_, _ = conn.(*tls.Conn).NetConn().Write([]byte("this is not a TLS record"))
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.Copy(io.Discard, conn) // until the client gives up on the connection
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	p, _ := schedPoster(t, srv.URL)
	trustTestServer(t, p, srv)
	sc := p.scheduledClient()
	sc.Transport = lateWriteHookTransport{next: sc.Transport}

	_, err := postScheduledOnce(p)
	if err == nil {
		t.Fatal("PostScheduled succeeded, want a failure reading the answer")
	}
	if !strings.Contains(err.Error(), "tls: ") {
		t.Fatalf("err = %v, want a TLS error from the body read", err)
	}
	if classifySend(err, false) != SendDefinite {
		t.Fatalf("control: with nothing recorded %v must read as a pre-write failure", err)
	}
	if IsDefiniteSendFailure(err) {
		t.Fatalf("a failure reading Slack's answer was classified definite, would be re-sent: %v", err)
	}
	if bodies.Load() != 1 {
		t.Fatalf("server received %d bodies, want exactly 1", bodies.Load())
	}
}
