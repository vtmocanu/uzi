package providers

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fixtures for the effort step. The auth and tool replies are the existing ones; effort replies must
// carry the minimum envelope the effort validator wants (a string id and model, among others).
const (
	effortMessage = `{"id":"msg_1","type":"message","role":"assistant","model":"corp-haiku","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`

	respAuthOK   = `{"object":"response","output":[]}`
	respToolBody = `{"object":"response","output":[{"type":"function_call","name":"uzi_probe","arguments":"{\"ok\":true}"}]}`
	effortRespOK = `{"id":"resp_1","object":"response","status":"completed","model":"corp-haiku","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}`
	respTextOnly = `{"object":"response","output":[{"type":"message","role":"assistant","content":[]}]}`
)

// effortProto describes one protocol's fake: where it is served and what a good reply looks like.
type effortProto struct {
	name     string
	protocol string
	loopback bool
	addr     string
	path     string
	authOK   string
	toolOK   string
	toolText string // a valid reply without the probe tool call
	accepted string
}

var effortProtos = []effortProto{
	{"messages", ProtocolAnth, false, "10.0.0.5", "/anthropic/v1/messages", okMessage, toolMessage, okMessage, effortMessage},
	{"responses", ProtocolResponses, true, "127.0.0.1", "/anthropic/responses", respAuthOK, respToolBody, respTextOnly, effortRespOK},
}

// effortGateway is a TLS fake gateway that tells the three steps apart by what the request body
// carries: an effort field (output_config or reasoning), else a tool list, else the auth request.
type effortGateway struct {
	srv *httptest.Server

	mu                 sync.Mutex
	reqs               []captured
	auth, tool, effort reply
	custom             http.HandlerFunc // when set, answers the effort request
}

func newEffortGateway(t *testing.T) *effortGateway {
	t.Helper()
	g := &effortGateway{}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(http.MaxBytesReader(w, r.Body, 1<<20))
		var keys map[string]json.RawMessage
		_ = json.Unmarshal(buf.Bytes(), &keys)
		g.mu.Lock()
		g.reqs = append(g.reqs, captured{path: r.URL.Path, header: r.Header.Clone(), body: buf.Bytes()})
		auth, tool, eff, custom := g.auth, g.tool, g.effort, g.custom
		g.mu.Unlock()
		_, hasOutputConfig := keys["output_config"]
		_, hasReasoning := keys["reasoning"]
		switch {
		case hasOutputConfig || hasReasoning:
			if custom != nil {
				custom(w, r)
				return
			}
			eff.write(w, r)
		case keys["tools"] != nil:
			tool.write(w, r)
		default:
			auth.write(w, r)
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

// set installs the replies and forgets earlier requests.
func (g *effortGateway) set(auth, tool, eff reply) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.auth, g.tool, g.effort, g.custom, g.reqs = auth, tool, eff, nil, nil
}

func (g *effortGateway) take() []captured {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.reqs
	g.reqs = nil
	return out
}

// newEffortProber is testProber for an effortGateway, with the step timeout set through ProbeConfig
// (zero keeps a generous 5 s so a loaded race run is not a flake).
func newEffortProber(t *testing.T, g *effortGateway, pr effortProto, timeout time.Duration) (*Prober, *dialRecorder) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(g.srv.Certificate())
	list := []string{probeBase}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	p := NewProber(ProbeConfig{
		Allowed:       func(u string) (string, bool) { return MatchAllowed(list, u, pr.loopback) },
		AllowLoopback: pr.loopback,
		RootCAs:       pool,
		StepTimeout:   timeout,
	})
	addr := netip.MustParseAddr(pr.addr)
	p.resolve = func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{addr}, nil }
	rec := &dialRecorder{to: g.srv.Listener.Addr().String()}
	p.dial = rec.dial
	return p, rec
}

func effortTarget(pr effortProto, level string) ProbeTarget {
	t := target()
	t.Protocol = pr.protocol
	t.Effort = level
	return t
}

func (pr effortProto) okAuth() reply  { return reply{status: 200, body: pr.authOK} }
func (pr effortProto) okTool() reply  { return reply{status: 200, body: pr.toolOK} }
func (pr effortProto) okReply() reply { return reply{status: 200, body: pr.accepted} }

// probeEffort runs one probe against g with the given replies and returns the result and the
// requests the gateway saw.
func probeEffort(t *testing.T, g *effortGateway, pr effortProto, level string, auth, tool, eff reply) (ProbeResult, []captured) {
	t.Helper()
	g.set(auth, tool, eff)
	p, _ := newEffortProber(t, g, pr, 0)
	res, err := p.Probe(context.Background(), effortTarget(pr, level))
	if err != nil {
		t.Fatal(err)
	}
	return res, g.take()
}

func TestProbeStepTimeout(t *testing.T) {
	if got := NewProber(ProbeConfig{}).StepTimeout(); got != DefaultProbeStepTimeout {
		t.Errorf("zero config step timeout = %v, want the default %v", got, DefaultProbeStepTimeout)
	}
	if got := NewProber(ProbeConfig{StepTimeout: 7 * time.Second}).StepTimeout(); got != 7*time.Second {
		t.Errorf("configured step timeout = %v, want 7s", got)
	}
	if got := NewProber(ProbeConfig{StepTimeout: -1}).StepTimeout(); got != DefaultProbeStepTimeout {
		t.Errorf("negative step timeout = %v, want the default", got)
	}
}

// The auth and tool payloads are what they were before the effort step existed.
func TestProbeAuthAndToolPayloadsAreUnchanged(t *testing.T) {
	want := map[string][2]string{
		ProtocolAnth: {
			`{"max_tokens":1,"messages":[{"content":"ping","role":"user"}],"model":"corp-haiku"}`,
			`{"max_tokens":64,"messages":[{"content":"Call the uzi_probe tool with ok set to true.","role":"user"}],"model":"corp-haiku","tool_choice":{"name":"uzi_probe","type":"tool"},"tools":[{"description":"Connectivity probe. Call it with ok set to true.","input_schema":{"properties":{"ok":{"type":"boolean"}},"type":"object"},"name":"uzi_probe"}]}`,
		},
		ProtocolResponses: {
			`{"input":"ping","max_output_tokens":16,"model":"corp-haiku","stream":false}`,
			`{"input":"Call the uzi_probe tool with ok set to true.","max_output_tokens":64,"model":"corp-haiku","stream":false,"tool_choice":{"name":"uzi_probe","type":"function"},"tools":[{"description":"Connectivity probe.","name":"uzi_probe","parameters":{"additionalProperties":false,"properties":{"ok":{"type":"boolean"}},"required":["ok"],"type":"object"},"strict":true,"type":"function"}]}`,
		},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, level := range []string{"", "medium"} {
			t.Run(pr.name+"/effort="+level, func(t *testing.T) {
				_, reqs := probeEffort(t, g, pr, level, pr.okAuth(), pr.okTool(), pr.okReply())
				if len(reqs) < 2 {
					t.Fatalf("%d requests", len(reqs))
				}
				if got := string(reqs[0].body); got != want[pr.protocol][0] {
					t.Errorf("auth payload = %s\nwant %s", got, want[pr.protocol][0])
				}
				if got := string(reqs[1].body); got != want[pr.protocol][1] {
					t.Errorf("tool payload = %s\nwant %s", got, want[pr.protocol][1])
				}
				for i := 0; i < 2; i++ {
					if h := reqs[i].header.Get("anthropic-beta"); h != "" {
						t.Errorf("request %d carries anthropic-beta %q; only the effort request does", i, h)
					}
				}
			})
		}
	}
}

func TestProbeEffortRequestCounts(t *testing.T) {
	g := newEffortGateway(t)
	hang := reply{hang: true}
	for _, pr := range effortProtos {
		t.Run(pr.name, func(t *testing.T) {
			type c struct {
				name         string
				level        string
				auth, tool   reply
				eff          reply
				timeout      time.Duration
				wantRequests int
				wantAuth     string
				wantEffort   string
				wantReason   string
			}
			cases := []c{
				{"auth 401", "medium", reply{status: 401}, pr.okTool(), pr.okReply(), 0, 1, AuthRejected, EffortNotRun, EffortReasonAuthNotOK},
				{"auth 403", "medium", reply{status: 403}, pr.okTool(), pr.okReply(), 0, 1, AuthRejected, EffortNotRun, EffortReasonAuthNotOK},
				{"auth 500", "medium", reply{status: 500}, pr.okTool(), pr.okReply(), 0, 1, AuthInconclusive, EffortNotRun, EffortReasonAuthNotOK},
				{"auth html", "medium", reply{status: 200, ctype: "text/html", body: htmlBody}, pr.okTool(), pr.okReply(), 0, 1, AuthInconclusive, EffortNotRun, EffortReasonAuthNotOK},
				{"auth 401 and no level", "", reply{status: 401}, pr.okTool(), pr.okReply(), 0, 1, AuthRejected, EffortNotRun, ""},
				{"no level", "", pr.okAuth(), pr.okTool(), pr.okReply(), 0, 2, AuthOK, EffortNotRun, ""},
				{"a level", "medium", pr.okAuth(), pr.okTool(), pr.okReply(), 0, 3, AuthOK, EffortAccepted, ""},
				{"tool not supported", "medium", pr.okAuth(), reply{status: 200, body: pr.toolText}, pr.okReply(), 0, 3, AuthOK, EffortAccepted, ""},
				{"tool 500", "medium", pr.okAuth(), reply{status: 500, body: "boom"}, pr.okReply(), 0, 3, AuthOK, EffortAccepted, ""},
				{"tool 401", "medium", pr.okAuth(), reply{status: 401}, pr.okReply(), 0, 3, AuthOK, EffortAccepted, ""},
				{"tool malformed", "medium", pr.okAuth(), reply{status: 200, body: "{not json"}, pr.okReply(), 0, 3, AuthOK, EffortAccepted, ""},
				{"tool timeout", "medium", pr.okAuth(), hang, pr.okReply(), 500 * time.Millisecond, 3, AuthOK, EffortAccepted, ""},
				{"effort 500 is not retried", "medium", pr.okAuth(), pr.okTool(), reply{status: 500, body: "boom"}, 0, 3, AuthOK, EffortInconclusive, ""},
				{"effort 429 is not retried", "medium", pr.okAuth(), pr.okTool(), reply{status: 429, body: "slow"}, 0, 3, AuthOK, EffortInconclusive, ""},
				{"effort timeout is not retried", "medium", pr.okAuth(), pr.okTool(), hang, 500 * time.Millisecond, 3, AuthOK, EffortInconclusive, ""},
				{"a level with no wire value sends nothing", "ultra", pr.okAuth(), pr.okTool(), pr.okReply(), 0, 2, AuthOK, EffortNotRun, EffortReasonNoWireValue},
				{"a level in the wrong case sends nothing", "Medium", pr.okAuth(), pr.okTool(), pr.okReply(), 0, 2, AuthOK, EffortNotRun, EffortReasonNoWireValue},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					g.set(tc.auth, tc.tool, tc.eff)
					p, _ := newEffortProber(t, g, pr, tc.timeout)
					res, err := p.Probe(context.Background(), effortTarget(pr, tc.level))
					if err != nil {
						t.Fatal(err)
					}
					reqs := g.take()
					if len(reqs) != tc.wantRequests {
						t.Fatalf("%d requests, want %d", len(reqs), tc.wantRequests)
					}
					if res.Auth != tc.wantAuth || res.Effort != tc.wantEffort || res.EffortReason != tc.wantReason {
						t.Fatalf("result = %+v, want auth %q effort %q reason %q", res, tc.wantAuth, tc.wantEffort, tc.wantReason)
					}
					if tc.wantRequests == 3 && !isEffortRequest(reqs[2].body) {
						t.Errorf("the third request carries no effort field: %s", reqs[2].body)
					}
					for i, r := range reqs {
						if i < 2 && isEffortRequest(r.body) {
							t.Errorf("request %d carries an effort field: %s", i, r.body)
						}
					}
				})
			}
		})
	}
}

func isEffortRequest(body []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return false
	}
	_, a := m["output_config"]
	_, b := m["reasoning"]
	return a || b
}

// A probe that cannot reach the auth step at all sends nothing, with or without a level.
func TestProbeEffortUnsupportedProtocolSendsNothing(t *testing.T) {
	p, rec := testProber(t, nil, true, "127.0.0.1")
	tg := target()
	tg.Protocol = ProtocolResponses
	tg.AuthStyle = AuthXAPIKey
	tg.Effort = "medium"
	res, err := p.Probe(context.Background(), tg)
	if err != nil || res.Effort != EffortNotRun || res.EffortReason != EffortReasonAuthNotOK || len(rec.recorded()) != 0 {
		t.Fatalf("result = %+v, %v, dials %v", res, err, rec.recorded())
	}
}

func TestProbeEffortRequestHeaders(t *testing.T) {
	fx := loadWireFixture(t)
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, style := range []string{AuthBearer, AuthXAPIKey} {
			if pr.protocol == ProtocolResponses && style == AuthXAPIKey {
				continue // the Responses protocol is bearer-only
			}
			t.Run(pr.name+"/"+style, func(t *testing.T) {
				g.set(pr.okAuth(), pr.okTool(), pr.okReply())
				p, _ := newEffortProber(t, g, pr, 0)
				tg := effortTarget(pr, "high")
				tg.AuthStyle = style
				res, err := p.Probe(context.Background(), tg)
				reqs := g.take()
				if err != nil || res.Effort != EffortAccepted || len(reqs) != 3 {
					t.Fatalf("result = %+v, %v, %d requests", res, err, len(reqs))
				}
				for i, r := range reqs {
					bearer, xkey := r.header.Values("Authorization"), r.header.Values("X-Api-Key")
					switch style {
					case AuthBearer:
						if len(bearer) != 1 || bearer[0] != "Bearer "+probeKey || len(xkey) != 0 {
							t.Errorf("request %d credential headers = %q / %q, want one bearer", i, bearer, xkey)
						}
					case AuthXAPIKey:
						if len(xkey) != 1 || xkey[0] != probeKey || len(bearer) != 0 {
							t.Errorf("request %d credential headers = %q / %q, want one x-api-key", i, bearer, xkey)
						}
					}
					if ct := r.header.Get("content-type"); ct != "application/json" {
						t.Errorf("request %d content-type = %q", i, ct)
					}
				}
				effort := reqs[2].header
				wantBeta := fx.headerValue(pr.protocol, "high", "anthropic-beta")
				if pr.protocol == ProtocolAnth {
					if wantBeta == "" {
						t.Fatal("the fixture has no anthropic-beta for the Messages protocol")
					}
					if got := effort.Values("anthropic-beta"); len(got) != 1 || got[0] != wantBeta {
						t.Errorf("anthropic-beta = %q, want [%q]", got, wantBeta)
					}
					if effort.Get("anthropic-version") != "2023-06-01" {
						t.Errorf("anthropic-version = %q", effort.Get("anthropic-version"))
					}
				} else {
					if wantBeta != "" || effort.Get("anthropic-beta") != "" || effort.Get("anthropic-version") != "" {
						t.Errorf("Responses effort request carries Anthropic headers: %v", effort)
					}
				}
			})
		}
	}
}

// A redirect on the effort step is refused like on the other two: nothing is followed, and the
// result is inconclusive.
func TestProbeEffortRefusesRedirects(t *testing.T) {
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			for _, sameHost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/sameHost=%v", pr.name, status, sameHost), func(t *testing.T) {
					receiver := newGateway(t, reply{status: 200, body: okMessage}, reply{})
					loc := receiver.srv.URL + "/steal"
					if sameHost {
						loc = "/other-tenant/effort"
					}
					g.set(pr.okAuth(), pr.okTool(), reply{status: status, location: loc})
					p, rec := newEffortProber(t, g, pr, 0)
					res, err := p.Probe(context.Background(), effortTarget(pr, "medium"))
					reqs := g.take()
					if err != nil || res.Effort != EffortInconclusive {
						t.Fatalf("result = %+v, %v", res, err)
					}
					if len(reqs) != 3 || len(rec.recorded()) != 3 {
						t.Errorf("%d requests and %d dials, want 3 and 3 (a followed redirect adds one of each)", len(reqs), len(rec.recorded()))
					}
					if n := len(receiver.requests()); n != 0 {
						t.Errorf("the redirect target was contacted %d time(s)", n)
					}
				})
			}
		}
	}
}

// What the composed effort request is worth on budget: it is small, the fixture's budget is not
// borrowed, and the reply a budget-limited gateway gives is accepted.
func TestProbeEffortRequestBudget(t *testing.T) {
	g := newEffortGateway(t)
	budget := map[string]string{ProtocolAnth: "max_tokens", ProtocolResponses: "max_output_tokens"}
	want := map[string]float64{ProtocolAnth: 16, ProtocolResponses: 64}
	for _, pr := range effortProtos {
		t.Run(pr.name, func(t *testing.T) {
			res, reqs := probeEffort(t, g, pr, "xhigh", pr.okAuth(), pr.okTool(), pr.okReply())
			if res.Effort != EffortAccepted || len(reqs) != 3 {
				t.Fatalf("result = %+v, %d requests", res, len(reqs))
			}
			body := reqs[2].body
			if len(body) == 0 || len(body) > MaxProbeRequestBytes {
				t.Fatalf("effort request is %d bytes, the cap is %d", len(body), MaxProbeRequestBytes)
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				t.Fatal(err)
			}
			if m[budget[pr.protocol]] != want[pr.protocol] {
				t.Errorf("%s = %v, want %v in %s", budget[pr.protocol], m[budget[pr.protocol]], want[pr.protocol], body)
			}
			for k := range m {
				if k == "max_tokens" && pr.protocol == ProtocolResponses || k == "max_output_tokens" && pr.protocol == ProtocolAnth {
					t.Errorf("the other protocol's budget field %q is in %s", k, body)
				}
			}
		})
	}
	t.Run("a budget-limited reply is accepted", func(t *testing.T) {
		limitedMessage := strings.Replace(effortMessage, `"end_turn"`, `"max_tokens"`, 1)
		limitedResponse := strings.Replace(effortRespOK, `"status":"completed"`, `"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`, 1)
		for i, pr := range effortProtos {
			body := []string{limitedMessage, limitedResponse}[i]
			res, _ := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: 200, body: body})
			if res.Effort != EffortAccepted {
				t.Errorf("%s: effort = %q", pr.name, res.Effort)
			}
		}
	})
}

// The effort step is where a gateway's own words arrive, in every status. None of them, and not the
// key, may reach the result or the logs; the fake requires the effort request and fails if the probe
// never made it.
func TestProbeEffortNeverLogsOrReturnsBodies(t *testing.T) {
	buf := &logBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const (
		prefix = "zqsentinelzqexception - "
		list   = "zqlistsentinelzq"
		value  = "zqvaluesentinelzq"
		keyEch = "zqkeysentinelzq"
		model  = "zqmodelsentinelzq"
	)
	sentinels := []string{"zqsentinelzq", list, value, keyEch, model, probeKey, "portal"}
	observed := func(field, v string) string {
		return fmt.Sprintf("%sunsupported %s value: '%s', expected one of ('xhigh','%s','low','off')", prefix, field, v, list)
	}
	apiError := func(msg string) string {
		return `{"error":{"message":` + jsonString(msg) + `,"param":null,"code":"400"}}`
	}
	echo := `{"error":{"message":"bad key ` + probeKey + ` ` + keyEch + `"}}`
	acceptedWithSentinels := map[string]string{
		ProtocolAnth:      strings.Replace(strings.Replace(effortMessage, "corp-haiku", model, 1), "msg_1", value, 1),
		ProtocolResponses: strings.Replace(strings.Replace(effortRespOK, "corp-haiku", model, 1), "resp_1", value, 1),
	}

	type c struct {
		name string
		eff  func(pr effortProto) reply
		want string
	}
	cases := []c{
		{"rejected, sentinels in the prefix and the list", func(effortProto) reply {
			return reply{status: 400, body: apiError(observed("reasoning_effort", "medium"))}
		}, EffortRejected},
		{"rejected on 422", func(effortProto) reply {
			return reply{status: 422, body: apiError(observed("reasoning_effort", "medium"))}
		}, EffortRejected},
		{"different level, sentinel as the quoted value", func(effortProto) reply {
			return reply{status: 400, body: apiError(observed("reasoning_effort", value))}
		}, EffortInconclusive},
		{"different field", func(effortProto) reply { return reply{status: 400, body: apiError(observed("max_tokens", "medium"))} }, EffortInconclusive},
		{"key echoed on 400", func(effortProto) reply { return reply{status: 400, body: echo} }, EffortInconclusive},
		{"key echoed on 401", func(effortProto) reply { return reply{status: 401, body: echo} }, EffortInconclusive},
		{"key echoed on 429", func(effortProto) reply { return reply{status: 429, body: echo} }, EffortInconclusive},
		{"key echoed on 500", func(effortProto) reply { return reply{status: 500, body: echo} }, EffortInconclusive},
		{"key echoed on 503", func(effortProto) reply { return reply{status: 503, body: echo} }, EffortInconclusive},
		{"html on 200", func(effortProto) reply { return reply{status: 200, ctype: "text/html", body: htmlBody + echo} }, EffortInconclusive},
		{"accepted, sentinels in the reply's id and model", func(pr effortProto) reply { return reply{status: 200, body: acceptedWithSentinels[pr.protocol]} }, EffortAccepted},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, tc := range cases {
			t.Run(pr.name+"/"+tc.name, func(t *testing.T) {
				res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), tc.eff(pr))
				if len(reqs) != 3 || !isEffortRequest(reqs[2].body) {
					t.Fatalf("the effort request was not observed: %d requests", len(reqs))
				}
				if res.Effort != tc.want || res.EffortReason != "" {
					t.Fatalf("effort = %q reason %q, want %q", res.Effort, res.EffortReason, tc.want)
				}
				if res.Auth != AuthOK || res.Tool != ToolPassed {
					t.Errorf("auth %q tool %q", res.Auth, res.Tool)
				}
				out := strings.ToLower(fmt.Sprintf("%+v", res))
				for _, s := range sentinels {
					if strings.Contains(out, strings.ToLower(s)) {
						t.Errorf("result %q carries %q", out, s)
					}
				}
			})
		}
	}
	logs := strings.ToLower(buf.String())
	for _, s := range sentinels {
		if strings.Contains(logs, strings.ToLower(s)) {
			t.Errorf("logs carry %q: %s", s, logs)
		}
	}
}

// The effort step reads a body only for a 2xx, 400 or 422. A 500 or 429 whose headers arrive and whose
// body then stalls is answered at once, because the body is never read; a probe that read it would
// wait out the step timeout.
func TestProbeEffortDoesNotReadOtherStatusBodies(t *testing.T) {
	const stepTimeout = 4 * time.Second
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{500, 429} {
			t.Run(fmt.Sprintf("%s/%d", pr.name, status), func(t *testing.T) {
				g.set(pr.okAuth(), pr.okTool(), reply{})
				g.mu.Lock()
				g.custom = func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-time.After(2 * stepTimeout):
					}
				}
				g.mu.Unlock()
				p, _ := newEffortProber(t, g, pr, stepTimeout)
				start := time.Now()
				res, err := p.Probe(context.Background(), effortTarget(pr, "medium"))
				elapsed := time.Since(start)
				if err != nil || res.Effort != EffortInconclusive || res.EffortReason != "" {
					t.Fatalf("result = %+v, %v", res, err)
				}
				if elapsed >= stepTimeout/2 {
					t.Errorf("the probe took %v with a %v step timeout: it waited on a body it should not read", elapsed, stepTimeout)
				}
				if n := len(g.take()); n != 3 {
					t.Errorf("%d requests, want 3", n)
				}
			})
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// A lying Content-Length (declared longer than what arrives) is an unreadable body: the probe never
// guesses from the part it got, 2xx or 400.
func TestProbeEffortLyingContentLength(t *testing.T) {
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		accepted := pr.accepted
		rejected := `{"error":{"message":"unsupported reasoning_effort value: 'medium', expected one of ('xhigh','high')","param":null,"code":"400"}}`
		for _, c := range []struct {
			name   string
			status int
			body   string
		}{{"2xx", 200, accepted}, {"400", 400, rejected}} {
			t.Run(pr.name+"/"+c.name, func(t *testing.T) {
				g.set(pr.okAuth(), pr.okTool(), reply{})
				g.mu.Lock()
				g.custom = func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Length", fmt.Sprint(len(c.body)+500))
					w.WriteHeader(c.status)
					_, _ = w.Write([]byte(c.body))
				}
				g.mu.Unlock()
				p, _ := newEffortProber(t, g, pr, 0)
				res, err := p.Probe(context.Background(), effortTarget(pr, "medium"))
				if err != nil || res.Effort != EffortInconclusive {
					t.Fatalf("result = %+v, %v", res, err)
				}
				if n := len(g.take()); n != 3 {
					t.Errorf("%d requests, want 3", n)
				}
			})
		}
	}
}
