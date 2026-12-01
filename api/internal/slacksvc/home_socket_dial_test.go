package slacksvc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// redirectToTest sends every request the Socket Mode client makes (apps.connections.open, which
// it addresses to slack.com) to the stub API server instead.
type redirectToTest struct{ target *url.URL }

func (r redirectToTest) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = r.target.Scheme, r.target.Host, r.target.Host
	return http.DefaultTransport.RoundTrip(out)
}

// fakeSocketServer is a Socket Mode peer: apps.connections.open answers with its websocket URL, and
// the websocket sends hello and then each envelope, recording the envelope ids the client acks.
type fakeSocketServer struct {
	api, ws *httptest.Server
	mu      sync.Mutex
	acked   []string
	ackedCh chan string
}

func newFakeSocketServer(t *testing.T, envelopes ...string) *fakeSocketServer {
	t.Helper()
	f := &fakeSocketServer{ackedCh: make(chan string, 16)}
	f.ws = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"api.slack.com"}})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","num_connections":1,"connection_info":{"app_id":"A1"},"debug_info":{"host":"test"}}`))
		for _, env := range envelopes {
			_ = c.Write(ctx, websocket.MessageText, []byte(env))
		}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var ack struct {
				EnvelopeID string `json:"envelope_id"`
			}
			if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
				f.mu.Lock()
				f.acked = append(f.acked, ack.EnvelopeID)
				f.mu.Unlock()
				f.ackedCh <- ack.EnvelopeID
			}
		}
	}))
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"url":"ws` + strings.TrimPrefix(f.ws.URL, "http") + `/link"}`))
	}))
	t.Cleanup(f.ws.Close)
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakeSocketServer) client(t *testing.T) *http.Client {
	t.Helper()
	target, err := url.Parse(f.api.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: redirectToTest{target: target}, Timeout: 10 * time.Second}
}

// run dials the fake server with dialSocketMode and returns a stop function that cancels the
// connection and waits for the dial to end.
func (f *fakeSocketServer) run(t *testing.T, messages MessageHandler) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- dialSocketMode(ctx, f.client(t), "xoxb-test", "xapp-test", nil, messages, func() {}, func() {})
	}()
	return func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("dialSocketMode after its context was cancelled = %v, want nil", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("dialSocketMode did not stop after its context was cancelled")
		}
	}
}

func (f *fakeSocketServer) waitAck(t *testing.T, id string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case got := <-f.ackedCh:
			if got == id {
				return
			}
		case <-deadline:
			t.Fatalf("envelope %s was never acked", id)
		}
	}
}

const (
	homeOpenEnvelope = `{"envelope_id":"env-home","type":"events_api","accepts_response_payload":false,"payload":` +
		`{"token":"t","team_id":"T1","api_app_id":"A1","type":"event_callback","event_id":"Ev1","event_time":1700000000,` +
		`"authorizations":[{"enterprise_id":"E1","team_id":"T1","user_id":"UBOT","is_bot":true}],` +
		`"event":{"type":"app_home_opened","user":"U123","channel":"D1","tab":"home","event_ts":"1.2"}}}`
	dmEnvelope = `{"envelope_id":"env-dm","type":"events_api","accepts_response_payload":false,"payload":` +
		`{"token":"t","team_id":"T1","api_app_id":"A1","type":"event_callback","event_id":"Ev2","event_time":1700000001,` +
		`"authorizations":[{"enterprise_id":"E1","team_id":"T1","user_id":"UBOT","is_bot":true}],` +
		`"event":{"type":"message","user":"U123","channel":"D1","channel_type":"im","text":"hello","ts":"1.3"}}}`
)

// The receive loop itself, over a real Socket Mode connection: an app_home_opened envelope reaches
// the Home handler with its installation, a DM reaches the message handler, and both are acked.
// This is the one test that exercises the dial loop's EventsAPI case rather than the routing seam.
func TestDialSocketModeRoutesEventsAPIToMessagesAndHome(t *testing.T) {
	f := newFakeSocketServer(t, homeOpenEnvelope, dmEnvelope)
	home := make(chan homeOpen, 1)
	msgs := make(chan MessageReply, 1)
	stop := f.run(t, EventHandlers{
		Messages: messageFunc(func(_ context.Context, m MessageReply) { msgs <- m }),
		Home:     homeFunc(func(o homeOpen) { home <- o }),
	})
	defer stop()

	select {
	case o := <-home:
		if o.user != "U123" || o.hash != "" || o.origin != "E1|T1|A1" || o.at.IsZero() {
			t.Fatalf("OpenedBy = %+v, want U123, no hash, origin E1|T1|A1", o)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the app_home_opened envelope never reached the Home handler")
	}
	select {
	case m := <-msgs:
		if m.SlackUserID != "U123" || m.Text != "hello" {
			t.Fatalf("message = %+v", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the DM envelope never reached the message handler")
	}
	f.waitAck(t, "env-home")
	f.waitAck(t, "env-dm")
}

// With no message handler configured (a plain nil), the loop's events_api guard keeps its old
// behaviour: nothing is routed, and the envelope is still acked.
func TestDialSocketModeWithNilMessagesStillAcksEventsAPI(t *testing.T) {
	f := newFakeSocketServer(t, homeOpenEnvelope)
	stop := f.run(t, nil)
	defer stop()
	f.waitAck(t, "env-home")
}

// messageFunc and homeFunc adapt closures to the handler interfaces.
type messageFunc func(ctx context.Context, m MessageReply)

func (f messageFunc) HandleMessage(ctx context.Context, m MessageReply) { f(ctx, m) }

type homeFunc func(o homeOpen)

func (f homeFunc) OpenedBy(user, hash, origin string, at time.Time) {
	f(homeOpen{user: user, hash: hash, origin: origin, at: at})
}
