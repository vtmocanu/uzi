package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

// homeReq is one request the stub Slack server received.
type homeReq struct {
	method string // the Web API method, from the path
	body   []byte
	form   url.Values // the url-encoded form (auth.test, bots.info) or the query (chat.getPermalink)
	bearer string     // the Authorization bearer token
}

// token is the credential the request carried: the bearer header (JSON and GET methods) or the
// form field (url-encoded POST methods).
func (r homeReq) token() string {
	if t := r.form.Get("token"); t != "" {
		return t
	}
	return r.bearer
}

// homeSlackServer is a stub Slack Web API: handlers by method name, every request recorded. A
// method with no handler answers 404, so an unexpected call is loud.
type homeSlackServer struct {
	t        *testing.T
	mu       sync.Mutex
	reqs     []homeReq
	handlers map[string]http.HandlerFunc
	srv      *httptest.Server
}

func newHomeSlackServer(t *testing.T) *homeSlackServer {
	t.Helper()
	s := &homeSlackServer{t: t, handlers: map[string]http.HandlerFunc{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := homeReq{
			method: strings.TrimPrefix(r.URL.Path, "/"),
			body:   body,
			form:   r.URL.Query(),
			bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			if f, err := url.ParseQuery(string(body)); err == nil {
				for k, v := range f {
					req.form[k] = v
				}
			}
		}
		s.mu.Lock()
		s.reqs = append(s.reqs, req)
		h := s.handlers[req.method]
		s.mu.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		// The handler reads the recorded request, not the (consumed) body.
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		h(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *homeSlackServer) on(method string, h http.HandlerFunc) {
	s.mu.Lock()
	s.handlers[method] = h
	s.mu.Unlock()
}

// reply makes method answer 200 with the JSON body.
func (s *homeSlackServer) reply(method, body string) {
	s.on(method, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
}

func (s *homeSlackServer) all(method string) []homeReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []homeReq
	for _, r := range s.reqs {
		if r.method == method {
			out = append(out, r)
		}
	}
	return out
}

func (s *homeSlackServer) count(method string) int { return len(s.all(method)) }

func (s *homeSlackServer) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

func (s *homeSlackServer) last(method string) homeReq {
	s.t.Helper()
	rs := s.all(method)
	if len(rs) == 0 {
		s.t.Fatalf("no %s request was made", method)
	}
	return rs[len(rs)-1]
}

// homePosterOver builds the production poster against the stub server and returns it with a
// client for its (fixed) token.
func homePosterOver(t *testing.T, s *homeSlackServer, b *SlackBudget) (*slackPoster, *homeClient) {
	t.Helper()
	p := NewPoster(func(context.Context) (string, error) { return "xoxb-home-a", nil }, s.srv.Client(), b).(*slackPoster)
	p.apiURL = s.srv.URL
	return p, &homeClient{api: p.newClient("xoxb-home-a")}
}

// publishWire is the JSON a views.publish request carried.
type publishWire struct {
	fields map[string]json.RawMessage
	UserID string `json:"user_id"`
	View   struct {
		Type            string           `json:"type"`
		PrivateMetadata string           `json:"private_metadata"`
		Blocks          []map[string]any `json:"blocks"`
	} `json:"view"`
}

func parsePublish(t *testing.T, r homeReq) publishWire {
	t.Helper()
	var w publishWire
	if err := json.Unmarshal(r.body, &w); err != nil {
		t.Fatalf("views.publish body is not JSON: %v: %s", err, r.body)
	}
	if err := json.Unmarshal(r.body, &w.fields); err != nil {
		t.Fatalf("views.publish body fields: %v", err)
	}
	return w
}

func (w publishWire) hash() (string, bool) {
	raw, ok := w.fields["hash"]
	if !ok {
		return "", false
	}
	var h string
	_ = json.Unmarshal(raw, &h)
	return h, true
}

func sectionBlock(text string, opts ...slack.SectionBlockOption) *slack.SectionBlock {
	return slack.NewSectionBlock(slack.NewTextBlockObject(slack.PlainTextType, text, false, false), nil, nil, opts...)
}

const publishOK = `{"ok":true,"view":{"id":"V1","hash":"newhash.1"}}`

var homeNonceRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// The wire forms slack-go gives the three Hash values: only a nil pointer omits the key. This is
// the reason PublishHomeEmpty passes nil, and a guard against a library upgrade changing it.
func TestSlackGoPublishRequestHashWireForms(t *testing.T) {
	empty, hash := "", "h1"
	for _, tc := range []struct {
		name     string
		hash     *string
		wantKey  bool
		wantJSON string
	}{
		{"nil sends no hash", nil, false, ""},
		{"pointer to empty sends an empty hash", &empty, true, `""`},
		{"pointer to a hash sends it", &hash, true, `"h1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(slack.PublishViewContextRequest{UserID: "U1", Hash: tc.hash})
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			got, has := m["hash"]
			if has != tc.wantKey || (has && string(got) != tc.wantJSON) {
				t.Fatalf("hash on the wire = %q (present %v), want present=%v %s", got, has, tc.wantKey, tc.wantJSON)
			}
		})
	}
}

// ---- PublishHomePopulated / PublishHomeEmpty.

func TestPublishHomePopulatedWithoutHashMakesNoCall(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	b, _ := newTestBudget()
	p, c := homePosterOver(t, s, b)
	_, err := p.PublishHomePopulated(context.Background(), c, "U1", []slack.Block{sectionBlock("x")}, "")
	if !errors.Is(err, ErrHomeNoRequestHash) {
		t.Fatalf("err = %v, want ErrHomeNoRequestHash", err)
	}
	if s.total() != 0 {
		t.Fatalf("an empty hash made %d HTTP calls, want 0", s.total())
	}
	if got := admitAll(b, MethodViewsPublish, 200); got != 80 {
		t.Fatalf("an empty hash consumed budget: %d of 80 left", got)
	}
}

func TestPublishHomePopulatedSendsTheExplicitHash(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	p, c := homePosterOver(t, s, nil)
	got, err := p.PublishHomePopulated(context.Background(), c, "U1", []slack.Block{sectionBlock("x")}, "prev.hash")
	if err != nil {
		t.Fatal(err)
	}
	if got != "newhash.1" {
		t.Fatalf("returned hash = %q, want the acknowledged view's hash", got)
	}
	w := parsePublish(t, s.last("views.publish"))
	if h, ok := w.hash(); !ok || h != "prev.hash" {
		t.Fatalf("request hash = %q (present %v), want prev.hash", h, ok)
	}
	if w.UserID != "U1" || w.View.Type != "home" {
		t.Fatalf("request = user %q type %q, want U1 home", w.UserID, w.View.Type)
	}
	if bearer := s.last("views.publish").bearer; bearer != "xoxb-home-a" { //nolint:gosec // G101: a fake bot-token fixture for the per-job token read, not a credential.
		t.Fatalf("authorization = %q", bearer)
	}
}

func TestPublishHomeEmptySendsNoHash(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	p, c := homePosterOver(t, s, nil)
	got, err := p.PublishHomeEmpty(context.Background(), c, "U1", []slack.Block{sectionBlock("link your account")})
	if err != nil {
		t.Fatal(err)
	}
	if got != "newhash.1" {
		t.Fatalf("returned hash = %q", got)
	}
	w := parsePublish(t, s.last("views.publish"))
	if h, ok := w.hash(); ok {
		t.Fatalf("an empty view sent a hash key (%q): it must be unconditional", h)
	}
}

// Slack acknowledging without a hash is acknowledged, not an error: the caller learns "" and
// bootstraps again.
func TestPublishHomeAcknowledgedWithoutHashReturnsEmptyHash(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", `{"ok":true}`)
	p, c := homePosterOver(t, s, nil)
	got, err := p.PublishHomeEmpty(context.Background(), c, "U1", []slack.Block{sectionBlock("x")})
	if err != nil || got != "" {
		t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestPublishHomeNonceInPrivateMetadataAndFirstBlockIDAndDiffersPerCall(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	p, c := homePosterOver(t, s, nil)

	first := sectionBlock("first", slack.SectionBlockOptionBlockID("orig-id"))
	second := sectionBlock("second", slack.SectionBlockOptionBlockID("keep-me"))
	blocks := []slack.Block{first, second, slack.NewDividerBlock()}

	for i := 0; i < 3; i++ {
		if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", blocks); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.PublishHomePopulated(context.Background(), c, "U1", blocks, "h"); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for i, r := range s.all("views.publish") {
		w := parsePublish(t, r)
		nonce := w.View.PrivateMetadata
		if !homeNonceRE.MatchString(nonce) {
			t.Fatalf("request %d: private_metadata %q is not a 128-bit hex nonce", i, nonce)
		}
		if seen[nonce] {
			t.Fatalf("request %d reused nonce %q", i, nonce)
		}
		seen[nonce] = true
		if len(w.View.Blocks) != 3 {
			t.Fatalf("request %d: %d blocks, want 3", i, len(w.View.Blocks))
		}
		if id := w.View.Blocks[0]["block_id"]; id != nonce {
			t.Fatalf("request %d: first block_id = %v, want the nonce %q", i, id, nonce)
		}
		// The rest of the first block is untouched, and only the first block is stamped.
		if w.View.Blocks[0]["type"] != "section" || !strings.Contains(string(r.body), `"text":"first"`) {
			t.Fatalf("request %d: first block lost its content: %v", i, w.View.Blocks[0])
		}
		if id := w.View.Blocks[1]["block_id"]; id != "keep-me" {
			t.Fatalf("request %d: second block_id = %v, want keep-me", i, id)
		}
		if _, ok := w.View.Blocks[2]["block_id"]; ok {
			t.Fatalf("request %d: the divider gained a block_id: %v", i, w.View.Blocks[2])
		}
	}

	// The caller's slice and blocks are not mutated.
	if blocks[0] != slack.Block(first) || first.BlockID != "orig-id" || first.ID() != "orig-id" {
		t.Fatalf("the caller's first block was mutated: %+v", first)
	}
	if len(blocks) != 3 {
		t.Fatalf("the caller's slice changed: %d", len(blocks))
	}
}

// A first block with no block_id of its own (the renderer leaves it to the poster), and block
// kinds that serialize differently, all carry the nonce.
func TestPublishHomeStampsAnyFirstBlockKind(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	p, c := homePosterOver(t, s, nil)
	for name, first := range map[string]slack.Block{
		"section, no id": sectionBlock("a"),
		"divider":        slack.NewDividerBlock(),
		"header":         slack.NewHeaderBlock(slack.NewTextBlockObject(slack.PlainTextType, "h", false, false)),
		"context":        slack.NewContextBlock("", slack.NewTextBlockObject(slack.PlainTextType, "c", false, false)),
	} {
		t.Run(name, func(t *testing.T) {
			before := s.count("views.publish")
			if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", []slack.Block{first, sectionBlock("b")}); err != nil {
				t.Fatal(err)
			}
			w := parsePublish(t, s.all("views.publish")[before])
			if w.View.Blocks[0]["block_id"] != w.View.PrivateMetadata || w.View.PrivateMetadata == "" {
				t.Fatalf("first block_id %v != nonce %q", w.View.Blocks[0]["block_id"], w.View.PrivateMetadata)
			}
		})
	}
}

func TestPublishHomeRefusesAViewWithNoBlocksWithoutACallOrBudget(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	b, _ := newTestBudget()
	p, c := homePosterOver(t, s, b)
	for name, blocks := range map[string][]slack.Block{"nil": nil, "empty": {}, "nil first": {nil}} {
		if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", blocks); err == nil {
			t.Fatalf("%s: a view with no first block must be refused", name)
		}
	}
	if _, err := p.PublishHomeEmpty(context.Background(), c, "", []slack.Block{sectionBlock("x")}); err == nil {
		t.Fatal("a publish for no user must be refused")
	}
	if s.total() != 0 || admitAll(b, MethodViewsPublish, 200) != 80 {
		t.Fatalf("a refused view made %d calls or consumed budget", s.total())
	}
}

func TestPublishHomeOutcomeClasses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		handler      http.HandlerFunc
		wantConflict bool
		wantRate     bool
		wantErr      bool // any error at all
	}{
		{
			name: "hash_conflict", wantConflict: true, wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false,"error":"hash_conflict"}`))
			},
		},
		{
			name: "429 with Retry-After", wantRate: true, wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
			},
		},
		{
			name: "429 without Retry-After", wantRate: true, wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
		},
		{
			name: "another slack error is ambiguous", wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
			},
		},
		{
			name: "invalid_auth is ambiguous too", wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
			},
		},
		{
			name: "http 500 is ambiguous", wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		},
		{
			name: "ok:false with no error text is ambiguous", wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":false}`))
			},
		},
		{
			name: "garbled body is ambiguous", wantErr: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":tr`))
			},
		},
	} {
		for _, kind := range []string{"empty", "populated"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				s := newHomeSlackServer(t)
				s.on("views.publish", tc.handler)
				p, c := homePosterOver(t, s, nil)
				blocks := []slack.Block{sectionBlock("x")}
				var hash string
				var err error
				if kind == "empty" {
					hash, err = p.PublishHomeEmpty(context.Background(), c, "U1", blocks)
				} else {
					hash, err = p.PublishHomePopulated(context.Background(), c, "U1", blocks, "prev")
				}
				if (err != nil) != tc.wantErr {
					t.Fatalf("err = %v, want error=%v", err, tc.wantErr)
				}
				if hash != "" {
					t.Fatalf("a failed publish returned hash %q", hash)
				}
				if got := errors.Is(err, ErrHomeHashConflict); got != tc.wantConflict {
					t.Fatalf("is hash conflict = %v, want %v (%v)", got, tc.wantConflict, err)
				}
				if got := errors.Is(err, ErrHomeRateLimited); got != tc.wantRate {
					t.Fatalf("is rate limited = %v, want %v (%v)", got, tc.wantRate, err)
				}
				if errors.Is(err, ErrSlackBudgetDenied) {
					t.Fatalf("a call that reached Slack is not a budget denial: %v", err)
				}
			})
		}
	}
}

// The 429's Retry-After survives classification and closes the method's budget window.
func TestPublishHome429KeepsRetryAfterAndClosesTheBudgetWindow(t *testing.T) {
	s := newHomeSlackServer(t)
	s.on("views.publish", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	b, clk := newTestBudget()
	p, c := homePosterOver(t, s, b)
	_, err := p.PublishHomeEmpty(context.Background(), c, "U1", []slack.Block{sectionBlock("x")})
	var rl *slack.RateLimitedError
	if !errors.Is(err, ErrHomeRateLimited) || !errors.As(err, &rl) || rl.RetryAfter != 20*time.Second {
		t.Fatalf("err = %v, want ErrHomeRateLimited carrying a 20s RateLimitedError", err)
	}
	if b.Admissible(MethodViewsPublish, PriorityDecision) {
		t.Fatal("a 429 must close the views.publish window")
	}
	before := s.total()
	if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", []slack.Block{sectionBlock("x")}); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("inside the window the next publish must be denied, got %v", err)
	}
	if s.total() != before {
		t.Fatal("a call denied by the 429 window reached Slack")
	}
	// Other methods are not poisoned by it.
	if !b.Admissible(MethodChatUpdate, PriorityDecision) || !b.Admissible(MethodChatGetPermalink, PriorityDecision) {
		t.Fatal("a views.publish 429 closed another method")
	}
	clk.advance(21 * time.Second)
	if !b.Admissible(MethodViewsPublish, PriorityDecision) {
		t.Fatal("the window must end after Retry-After")
	}
}

func TestPublishHomeBudgetDenialMakesNoHTTPCall(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	b, _ := newTestBudget()
	drainMethod(t, b, MethodViewsPublish, 80, 0)
	p, c := homePosterOver(t, s, b)
	blocks := []slack.Block{sectionBlock("x")}
	if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", blocks); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("empty: err = %v, want ErrSlackBudgetDenied", err)
	}
	if _, err := p.PublishHomePopulated(context.Background(), c, "U1", blocks, "h"); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("populated: err = %v, want ErrSlackBudgetDenied", err)
	}
	if s.total() != 0 {
		t.Fatalf("a denied publish made %d HTTP calls", s.total())
	}
}

// Every attempt that reaches Slack spends exactly one views.publish token, whatever its outcome,
// and chat.update is untouched.
func TestPublishHomeSpendsOneTokenPerHTTPAttempt(t *testing.T) {
	s := newHomeSlackServer(t)
	var n atomic.Int64
	s.on("views.publish", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if n.Add(1) == 2 {
			_, _ = w.Write([]byte(`{"ok":false,"error":"hash_conflict"}`))
			return
		}
		_, _ = w.Write([]byte(publishOK))
	})
	b, _ := newTestBudget()
	p, c := homePosterOver(t, s, b)
	blocks := []slack.Block{sectionBlock("x")}
	_, _ = p.PublishHomeEmpty(context.Background(), c, "U1", blocks)
	_, _ = p.PublishHomePopulated(context.Background(), c, "U1", blocks, "h") // hash_conflict
	_, _ = p.PublishHomePopulated(context.Background(), c, "U1", blocks, "")  // no call
	if s.count("views.publish") != 2 {
		t.Fatalf("calls = %d, want 2", s.count("views.publish"))
	}
	if got := admitAll(b, MethodViewsPublish, 200); got != 78 {
		t.Fatalf("%d views.publish tokens left, want 78 (two attempts spent)", got)
	}
	if got := admitAll(b, MethodChatUpdate, 200); got != 40 {
		t.Fatalf("chat.update lost tokens to a Home publish: %d of 40 left", got)
	}
}

// The priority on the context decides admission: a telemetry-priority publish needs 10 free
// tokens, a decision-priority one needs 1.
func TestPublishHomeAdmissionUsesTheContextPriority(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	b, _ := newTestBudget()
	drainMethod(t, b, MethodViewsPublish, 80, 5)
	p, c := homePosterOver(t, s, b)
	blocks := []slack.Block{sectionBlock("x")}
	tele := WithSlackPriority(context.Background(), PriorityTelemetry)
	if _, err := p.PublishHomeEmpty(tele, c, "U1", blocks); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("telemetry with 5 left: %v", err)
	}
	if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", blocks); err != nil {
		t.Fatalf("decision (the default) with 5 left: %v", err)
	}
	if s.count("views.publish") != 1 {
		t.Fatalf("calls = %d, want 1", s.count("views.publish"))
	}
}

func TestPublishHomeTransportFailureIsAmbiguous(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("views.publish", publishOK)
	p, c := homePosterOver(t, s, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.PublishHomeEmpty(ctx, c, "U1", []slack.Block{sectionBlock("x")})
	if err == nil || errors.Is(err, ErrHomeHashConflict) || errors.Is(err, ErrHomeRateLimited) || errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("a cancelled call must be a plain wrapped error, got %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the cause must stay in the chain: %v", err)
	}
}

// ---- InstallClient.

const (
	authTestGrid    = `{"ok":true,"team_id":"T1","enterprise_id":"E1","bot_id":"B1","user_id":"U9"}`
	authTestNonGrid = `{"ok":true,"team_id":"T1","bot_id":"B1","user_id":"U9"}`
	botsInfoApp     = `{"ok":true,"bot":{"id":"B1","app_id":"A1"}}`
)

func TestInstallClientBuildsTheKeyFromAuthTestAndBotsInfo(t *testing.T) {
	for name, tc := range map[string]struct{ auth, want string }{
		"enterprise grid":  {authTestGrid, "E1|T1|A1"},
		"single workspace": {authTestNonGrid, "|T1|A1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newHomeSlackServer(t)
			s.reply("auth.test", tc.auth)
			s.reply("bots.info", botsInfoApp)
			p, _ := homePosterOver(t, s, nil)
			c, key, err := p.InstallClient(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if key != tc.want || c == nil || c.api == nil {
				t.Fatalf("got key %q client %v, want %q and a client", key, c, tc.want)
			}
			if got := s.last("bots.info").form.Get("bot"); got != "B1" {
				t.Fatalf("bots.info asked about bot %q, want the bot auth.test named (B1)", got)
			}
			if got := s.last("auth.test").token(); got != "xoxb-home-a" {
				t.Fatalf("auth.test carried token %q", got)
			}
		})
	}
}

func TestInstallClientRefusesEmptyTeamBotOrApp(t *testing.T) {
	for _, tc := range []struct {
		name, auth, bots string
		wantBotsInfo     int
	}{
		{"empty team", `{"ok":true,"team_id":"","bot_id":"B1"}`, botsInfoApp, 0},
		{"no team field", `{"ok":true,"bot_id":"B1"}`, botsInfoApp, 0},
		{"empty bot", `{"ok":true,"team_id":"T1","bot_id":""}`, botsInfoApp, 0},
		{"empty app", authTestGrid, `{"ok":true,"bot":{"id":"B1","app_id":""}}`, 1},
		{"no bot object", authTestGrid, `{"ok":true}`, 1},
		{"auth.test not ok", `{"ok":false,"error":"invalid_auth"}`, botsInfoApp, 0},
		{"bots.info not ok", authTestGrid, `{"ok":false,"error":"bot_not_found"}`, 1},
		{"separator in a part", `{"ok":true,"team_id":"T|1","bot_id":"B1"}`, botsInfoApp, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHomeSlackServer(t)
			s.reply("auth.test", tc.auth)
			s.reply("bots.info", tc.bots)
			p, _ := homePosterOver(t, s, nil)
			c, key, err := p.InstallClient(context.Background())
			if err == nil || c != nil || key != "" {
				t.Fatalf("got (%v, %q, %v), want a refusal", c, key, err)
			}
			if got := s.count("bots.info"); got != tc.wantBotsInfo {
				t.Fatalf("bots.info calls = %d, want %d", got, tc.wantBotsInfo)
			}
			// A refusal is not cached: the next call asks Slack again.
			_, _, _ = p.InstallClient(context.Background())
			if got := s.count("auth.test"); got != 2 {
				t.Fatalf("auth.test calls after two refused attempts = %d, want 2 (refusals are not cached)", got)
			}
		})
	}
}

func TestInstallClientCachesTheKeyPerTokenDigest(t *testing.T) {
	s := newHomeSlackServer(t)
	// The answer depends on the token the request carried: two tokens, two workspaces.
	s.on("auth.test", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("token") == "xoxb-home-b" {
			_, _ = w.Write([]byte(`{"ok":true,"team_id":"T2","bot_id":"B2"}`))
			return
		}
		_, _ = w.Write([]byte(authTestGrid))
	})
	s.on("bots.info", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("token") == "xoxb-home-b" {
			_, _ = w.Write([]byte(`{"ok":true,"bot":{"id":"B2","app_id":"A2"}}`))
			return
		}
		_, _ = w.Write([]byte(botsInfoApp))
	})
	var mu sync.Mutex
	token := "xoxb-home-a" //nolint:gosec // G101: a fake bot-token fixture for the per-job token read, not a credential.
	var reads int
	p := NewPoster(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		reads++
		return token, nil
	}, s.srv.Client(), nil).(*slackPoster)
	p.apiURL = s.srv.URL
	ctx := context.Background()

	c1, k1, err := p.InstallClient(ctx)
	if err != nil || k1 != "E1|T1|A1" {
		t.Fatalf("first: %q %v", k1, err)
	}
	c2, k2, err := p.InstallClient(ctx)
	if err != nil || k2 != k1 {
		t.Fatalf("second: %q %v", k2, err)
	}
	if s.count("auth.test") != 1 || s.count("bots.info") != 1 {
		t.Fatalf("the same token must be resolved once: auth.test=%d bots.info=%d", s.count("auth.test"), s.count("bots.info"))
	}
	if c1 == c2 || c1.api == c2.api {
		t.Fatal("each job gets its own client")
	}
	if reads != 2 {
		t.Fatalf("token reads = %d, want exactly one per InstallClient call", reads)
	}

	// A token change re-resolves, and the new key is the new workspace's.
	mu.Lock()
	token = "xoxb-home-b" //nolint:gosec // G101: a fake bot-token fixture for the per-job token read, not a credential.
	mu.Unlock()
	_, k3, err := p.InstallClient(ctx)
	if err != nil || k3 != "|T2|A2" {
		t.Fatalf("after a token change: %q %v", k3, err)
	}
	if s.count("auth.test") != 2 || s.count("bots.info") != 2 {
		t.Fatalf("a changed token must re-resolve: auth.test=%d bots.info=%d", s.count("auth.test"), s.count("bots.info"))
	}
	// Back to the first token: its entry is still cached, no new call, and the key is its own.
	mu.Lock()
	token = "xoxb-home-a" //nolint:gosec // G101: a fake bot-token fixture for the per-job token read, not a credential.
	mu.Unlock()
	_, k4, err := p.InstallClient(ctx)
	if err != nil || k4 != "E1|T1|A1" || s.count("auth.test") != 2 {
		t.Fatalf("returning to the first token: %q %v auth.test=%d", k4, err, s.count("auth.test"))
	}
}

// The client is bound to the token read at InstallClient: a rotation after it does not change the
// credential of the job's later calls.
func TestInstallClientBindsTheJobToOneTokenRead(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("auth.test", authTestGrid)
	s.reply("bots.info", botsInfoApp)
	s.reply("views.publish", publishOK)
	var mu sync.Mutex
	token := "xoxb-home-a" //nolint:gosec // G101: a fake bot-token fixture for the per-job token read, not a credential.
	p := NewPoster(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return token, nil
	}, s.srv.Client(), nil).(*slackPoster)
	p.apiURL = s.srv.URL

	c, _, err := p.InstallClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	token = "xoxb-home-b" //nolint:gosec // G101: rotated mid-job; a fake bot-token fixture, not a credential.
	mu.Unlock()
	if _, err := p.PublishHomeEmpty(context.Background(), c, "U1", []slack.Block{sectionBlock("x")}); err != nil {
		t.Fatal(err)
	}
	if got := s.last("views.publish").bearer; got != "xoxb-home-a" {
		t.Fatalf("the job's publish used token %q, want the one read at InstallClient", got)
	}
}

func TestInstallClientTokenErrors(t *testing.T) {
	p := NewPoster(func(context.Context) (string, error) { return "", nil }, nil, nil).(*slackPoster)
	if c, key, err := p.InstallClient(context.Background()); err == nil || c != nil || key != "" {
		t.Fatalf("an unset token must be refused: (%v, %q, %v)", c, key, err)
	}
	boom := errors.New("settings down")
	p = NewPoster(func(context.Context) (string, error) { return "", boom }, nil, nil).(*slackPoster)
	if _, _, err := p.InstallClient(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("a token read error must propagate: %v", err)
	}
}

// ---- GetPermalink.

func TestGetPermalinkReturnsTheLinkUnderItsOwnBudget(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("chat.getPermalink", `{"ok":true,"channel":"D1","permalink":"https://example.slack.com/archives/D1/p123"}`)
	b, _ := newTestBudget()
	p, c := homePosterOver(t, s, b)
	got, err := p.GetPermalink(context.Background(), c, "D1", "123.456")
	if err != nil || got != "https://example.slack.com/archives/D1/p123" {
		t.Fatalf("got (%q, %v)", got, err)
	}
	q := s.last("chat.getPermalink").form
	if q.Get("channel") != "D1" || q.Get("message_ts") != "123.456" {
		t.Fatalf("query = %v", q)
	}
	if s.last("chat.getPermalink").bearer != "xoxb-home-a" {
		t.Fatalf("bearer = %q", s.last("chat.getPermalink").bearer)
	}
	if got := admitAll(b, MethodChatGetPermalink, 200); got != 39 {
		t.Fatalf("%d permalink tokens left, want 39 (one spent)", got)
	}
	if got := admitAll(b, MethodViewsPublish, 200); got != 80 {
		t.Fatalf("a permalink lookup spent views.publish budget: %d of 80 left", got)
	}
}

func TestGetPermalinkBudgetDenialMakesNoCall(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("chat.getPermalink", `{"ok":true,"permalink":"https://example.slack.com/x"}`)
	b, _ := newTestBudget()
	drainMethod(t, b, MethodChatGetPermalink, 40, 0)
	p, c := homePosterOver(t, s, b)
	if _, err := p.GetPermalink(context.Background(), c, "D1", "1.2"); !errors.Is(err, ErrSlackBudgetDenied) {
		t.Fatalf("err = %v, want ErrSlackBudgetDenied", err)
	}
	if s.total() != 0 {
		t.Fatalf("a denied lookup made %d calls", s.total())
	}
}

func TestGetPermalinkErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantRate   bool
	}{
		{"slack error", `{"ok":false,"error":"message_not_found"}`, 200, false},
		{"empty permalink", `{"ok":true,"permalink":""}`, 200, false},
		{"rate limited", ``, http.StatusTooManyRequests, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHomeSlackServer(t)
			s.on("chat.getPermalink", func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 200 {
					w.Header().Set("Retry-After", "9")
					w.WriteHeader(tc.status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			b, clk := newTestBudget()
			p, c := homePosterOver(t, s, b)
			got, err := p.GetPermalink(context.Background(), c, "D1", "1.2")
			if err == nil || got != "" {
				t.Fatalf("got (%q, %v), want an error", got, err)
			}
			var rl *slack.RateLimitedError
			if errors.As(err, &rl) != tc.wantRate {
				t.Fatalf("rate limited = %v, want %v (%v)", errors.As(err, &rl), tc.wantRate, err)
			}
			if tc.wantRate {
				if b.Admissible(MethodChatGetPermalink, PriorityDecision) {
					t.Fatal("a 429 must close the chat.getPermalink window")
				}
				clk.advance(10 * time.Second)
				if !b.Admissible(MethodChatGetPermalink, PriorityDecision) {
					t.Fatal("the window must end after Retry-After")
				}
			}
		})
	}
	// Missing arguments are refused before any call or budget.
	s := newHomeSlackServer(t)
	b, _ := newTestBudget()
	p, c := homePosterOver(t, s, b)
	if _, err := p.GetPermalink(context.Background(), c, "", "1.2"); err == nil {
		t.Fatal("an empty channel must be refused")
	}
	if _, err := p.GetPermalink(context.Background(), c, "D1", ""); err == nil {
		t.Fatal("an empty ts must be refused")
	}
	if s.total() != 0 || admitAll(b, MethodChatGetPermalink, 200) != 40 {
		t.Fatal("a refused lookup made a call or spent budget")
	}
}
