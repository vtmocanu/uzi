package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Router-level coverage of the provider Test effort check (issue #5112) on both Test routes, against a
// loopback fake gateway that tells the three probe requests apart and records each. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

const (
	effortAnthropicOK   = `{"type":"message","role":"assistant","id":"msg_ok","model":"corp-haiku","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`
	effortAnthropicTool = `{"type":"message","role":"assistant","id":"msg_tool","model":"corp-haiku","content":[{"type":"tool_use","id":"t","name":"uzi_probe","input":{"ok":true}}],"stop_reason":"tool_use"}`
	effortResponsesOK   = `{"id":"resp_ok","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}`
	effortResponsesTool = `{"id":"resp_tool","object":"response","status":"completed","output":[{"type":"function_call","name":"uzi_probe","arguments":"{\"ok\":true}"}]}`

	// The fixed 400 text of an invalid effort level.
	effortBadLevelMessage = "effort must be one of low, medium, high, xhigh, max"

	// Lower-case sentinels that fit the observed gateway error shape's character classes: none may ever
	// reach a response, an audit line or a log record.
	effortSentinelPrefix = "zqsentinelzq"
	effortSentinelList   = "zqlistsentinelzq"
	// effortSentinelValue is the quoted value in the different-level control: a value that is not the
	// level the Test sent.
	effortSentinelValue = "zqvaluesentinelzq"
)

// effortGatewayReq is one request the fake gateway received.
type effortGatewayReq struct {
	kind string // "auth", "tool" or "effort"
	auth string
	body []byte
}

// effortGateway is a loopback gateway that answers every probe step with a valid envelope for its
// protocol (the effort request included, so an effort check passes) unless told to refuse the effort
// request, and that can delay every answer.
type effortGateway struct {
	srv       *httptest.Server
	responses bool

	mu           sync.Mutex
	reqs         []effortGatewayReq
	delay        time.Duration
	effortStatus int    // 0: answer the effort request with a valid envelope
	effortReply  string // the body of a non-zero effortStatus answer
	authStatus   int    // 0: answer the auth request with a valid envelope; else this bare status
}

func newEffortGateway(t *testing.T, responses bool) *effortGateway {
	t.Helper()
	g := &effortGateway{responses: responses}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		kind := "auth"
		switch s := string(body); {
		case strings.Contains(s, `"tools"`):
			kind = "tool"
		case strings.Contains(s, `"output_config"`) || strings.Contains(s, `"reasoning"`):
			kind = "effort"
		}
		g.mu.Lock()
		g.reqs = append(g.reqs, effortGatewayReq{kind: kind, auth: r.Header.Get("Authorization"), body: body})
		delay, status, reply, authStatus := g.delay, g.effortStatus, g.effortReply, g.authStatus
		g.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "application/json")
		if kind == "auth" && authStatus != 0 {
			w.WriteHeader(authStatus)
			_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		if kind == "effort" && status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
			return
		}
		switch {
		case kind == "tool" && g.responses:
			_, _ = w.Write([]byte(effortResponsesTool))
		case kind == "tool":
			_, _ = w.Write([]byte(effortAnthropicTool))
		case g.responses:
			_, _ = w.Write([]byte(effortResponsesOK))
		default:
			_, _ = w.Write([]byte(effortAnthropicOK))
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *effortGateway) requests() []effortGatewayReq {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]effortGatewayReq(nil), g.reqs...)
}

func (g *effortGateway) kinds() []string {
	var out []string
	for _, r := range g.requests() {
		out = append(out, r.kind)
	}
	return out
}

func (g *effortGateway) refuseEffort(status int, reply string) {
	g.mu.Lock()
	g.effortStatus, g.effortReply = status, reply
	g.mu.Unlock()
}

// rejectAuth makes the gateway answer the auth request (and so end the probe) with this status.
func (g *effortGateway) rejectAuth(status int) {
	g.mu.Lock()
	g.authStatus = status
	g.mu.Unlock()
}

func (g *effortGateway) setDelay(d time.Duration) {
	g.mu.Lock()
	g.delay = d
	g.mu.Unlock()
}

// sentLevel is the level the last effort request carried (empty when none was sent), read from the
// field path of the gateway's protocol.
func (g *effortGateway) sentLevel(t *testing.T) string {
	t.Helper()
	reqs := g.requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].kind != "effort" {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(reqs[i].body, &body); err != nil {
			t.Fatalf("effort request body is not JSON: %v", err)
		}
		holder := "output_config"
		if g.responses {
			holder = "reasoning"
		}
		inner, _ := body[holder].(map[string]any)
		level, _ := inner["effort"].(string)
		return level
	}
	return ""
}

// decodeTestResult strictly decodes a 200 Test body.
func decodeTestResult(t *testing.T, rec *httptest.ResponseRecorder) apitypes.ProviderTestResultDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("test = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var out apitypes.ProviderTestResultDTO
	if err := strictUnmarshal(rec.Body.Bytes(), &out); err != nil || out.Probe == nil || out.EffortCheck == nil {
		t.Fatalf("test body = %s (%v), want a probe and an effort_check", rec.Body.String(), err)
	}
	return out
}

func wantEffortCheck(t *testing.T, what string, got *apitypes.ProviderEffortCheckDTO, want apitypes.ProviderEffortCheckDTO) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s: effort_check = %+v, want %+v", what, got, want)
	}
}

// effortProviderBody is a create body for a personal provider of the gateway: the Claude engine at
// <srv>/anthropic, or the Codex engine over the Responses protocol at <srv>/v1.
func effortProviderBody(g *effortGateway, name string) (body, base string) {
	if g.responses {
		base = g.srv.URL + "/v1"
		return `{"name":"` + name + `","engine":"codex","protocol":"openai_responses","base_url":"` + base +
			`","auth_style":"bearer","model_map":{"default":{"model":"gateway-default"}}}`, base
	}
	base = g.srv.URL + "/anthropic"
	return strings.Replace(strings.Replace(validCreateBody, testGatewayURL, base, 1), "corp-gw", name, 1), base
}

// effortFixture is a personal provider with a key, at an effort gateway.
func effortFixture(t *testing.T, responses bool) (providerFixture, *effortGateway, apitypes.ProviderDTO, string) {
	t.Helper()
	g := newEffortGateway(t, responses)
	body, base := effortProviderBody(g, "effort-gw")
	f := newProviderFixture(t, base)
	f.h.cfg.ProviderAllowLoopback = true
	p := f.create(t, body)
	f.setKey(t, p.ID)
	model := "corp-haiku"
	if responses {
		model = "gateway-default"
	}
	return f, g, p, model
}

func (f providerFixture) setEffortPref(t *testing.T, codex bool, value string) {
	t.Helper()
	text := pgtype.Text{}
	if value != "" {
		text = pgconv.Text(value)
	}
	var err error
	if codex {
		_, err = f.h.q.SetUserDefaultCodexEffort(context.Background(), store.SetUserDefaultCodexEffortParams{ID: f.user, DefaultCodexEffort: text})
	} else {
		_, err = f.h.q.SetUserDefaultEffort(context.Background(), store.SetUserDefaultEffortParams{ID: f.user, DefaultEffort: text})
	}
	if err != nil {
		t.Fatalf("set the effort preference: %v", err)
	}
}

func testPathOf(p apitypes.ProviderDTO) string { return "/api/me/providers/" + p.ID + "/test" }

// An explicit level is honoured on the user route for both engines and every level: the effort check
// carries the level, the probe model and source "requested", and the gateway saw a third, effort-bearing
// request holding that level in the protocol's effort field.
func TestProviderTestEffortRequestedLevelLiveDB(t *testing.T) {
	for _, engine := range []struct {
		name      string
		responses bool
	}{{"claude", false}, {"codex", true}} {
		t.Run(engine.name, func(t *testing.T) {
			f, gw, p, model := effortFixture(t, engine.responses)
			// A saved preference of another level must not matter when the request names one.
			f.setEffortPref(t, engine.responses, "low")
			for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
				before := len(gw.requests())
				rec := bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, `{"effort":"`+level+`"}`)
				out := decodeTestResult(t, rec)
				if out.Probe.AuthResult != "ok" || out.Probe.ToolResult != "passed" {
					t.Errorf("%s: probe = %+v, want ok/passed", level, out.Probe)
				}
				wantEffortCheck(t, level, out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: level, Model: model, Source: "requested"})
				if got := gw.kinds()[before:]; !slices.Equal(got, []string{"auth", "tool", "effort"}) {
					t.Errorf("%s: gateway saw %v, want auth, tool, effort", level, got)
				}
				if got := gw.sentLevel(t); got != level {
					t.Errorf("%s: the effort request carried %q", level, got)
				}
			}
		})
	}
}

// An omitted level resolves through the caller's own preference (agenttmpl.ResolveHarnessEffort), per
// engine: unset is the built-in medium, a level is that level from the user default, "runtime" sends no
// effort request at all. "" and null mean omitted.
func TestProviderTestEffortResolvesCallerPreferenceLiveDB(t *testing.T) {
	for _, engine := range []struct {
		name      string
		responses bool
	}{{"claude", false}, {"codex", true}} {
		t.Run(engine.name, func(t *testing.T) {
			f, gw, p, model := effortFixture(t, engine.responses)
			// The other engine's preference is set to a different level and must never be read.
			f.setEffortPref(t, !engine.responses, "low")

			cases := []struct {
				pref string
				body string
				want apitypes.ProviderEffortCheckDTO
				reqs []string
			}{
				{"", "", apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "medium", Model: model, Source: "builtin"}, []string{"auth", "tool", "effort"}},
				{"", `{}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "medium", Model: model, Source: "builtin"}, []string{"auth", "tool", "effort"}},
				{"high", "", apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: model, Source: "user_default"}, []string{"auth", "tool", "effort"}},
				{"high", `{"effort":""}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: model, Source: "user_default"}, []string{"auth", "tool", "effort"}},
				{"high", `{"effort":null}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: model, Source: "user_default"}, []string{"auth", "tool", "effort"}},
				{"runtime", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: model, Source: "user_default", Reason: "runtime_default"}, []string{"auth", "tool"}},
				{"runtime", `{"effort":null}`, apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: model, Source: "user_default", Reason: "runtime_default"}, []string{"auth", "tool"}},
				// A named level wins over a runtime-default preference.
				{"runtime", `{"effort":"max"}`, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "max", Model: model, Source: "requested"}, []string{"auth", "tool", "effort"}},
			}
			for _, c := range cases {
				f.setEffortPref(t, engine.responses, c.pref)
				before := len(gw.requests())
				out := decodeTestResult(t, bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, c.body))
				name := "pref=" + c.pref + " body=" + c.body
				wantEffortCheck(t, name, out.EffortCheck, c.want)
				if got := gw.kinds()[before:]; !slices.Equal(got, c.reqs) {
					t.Errorf("%s: gateway saw %v, want %v", name, got, c.reqs)
				}
				if c.want.Level != "" && gw.sentLevel(t) != c.want.Level {
					t.Errorf("%s: the effort request carried %q, want %q", name, gw.sentLevel(t), c.want.Level)
				}
			}
		})
	}
}

// A recipient of a per_user_key shared definition tests with their own key, so the caller's own
// preference decides; the admin's preference never does.
func TestProviderTestEffortPerUserKeyUsesCallerPreferenceLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	gw := newEffortGateway(t, false)
	s.base = gw.srv.URL + "/anthropic"
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
	s.shared = s.createShared(t, "shared-"+uuid.NewString()[:8], "bearer")
	s.b.putKeyFor(t, s.shared.ID, testProviderKey)
	s.c.putKeyFor(t, s.shared.ID, "dummy-gateway-key-cccc")
	s.b.setEffortPref(t, false, "high")
	s.admin.setEffortPref(t, false, "low")
	// C has no preference: the built-in level.

	before := len(gw.requests())
	out := decodeTestResult(t, bearerReqBody(s.b.router, http.MethodPost, s.sharedPath()+"/test", s.b.uzc, ""))
	wantEffortCheck(t, "recipient with a preference", out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "corp-haiku", Source: "user_default"})
	if got := gw.sentLevel(t); got != "high" || len(gw.requests())-before != 3 {
		t.Errorf("recipient B: effort request carried %q after %d requests, want high after 3", got, len(gw.requests())-before)
	}
	out = decodeTestResult(t, bearerReqBody(s.c.router, http.MethodPost, s.sharedPath()+"/test", s.c.uzc, ""))
	wantEffortCheck(t, "recipient without a preference", out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "medium", Model: "corp-haiku", Source: "builtin"})
	// A requested level wins over the recipient's preference.
	out = decodeTestResult(t, bearerReqBody(s.b.router, http.MethodPost, s.sharedPath()+"/test", s.b.uzc, `{"effort":"xhigh"}`))
	wantEffortCheck(t, "recipient with a requested level", out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "xhigh", Model: "corp-haiku", Source: "requested"})
}

// A body naming an invalid level (including the preference-only "runtime"), a non-string, an unknown
// member, a malformed body or an oversized one is a 400 with the fixed text before anything else
// happens: no gateway request, no echo of the value, and no limiter admission, on both routes.
func TestProviderTestEffortInvalidBodyIs400BeforeAdmissionLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	gw := newEffortGateway(t, false)
	s.base = gw.srv.URL + "/anthropic"
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
	s.f.h.providerProbeLimiter = providers.NewProbeLimiter()
	userProvider := s.f.create(t, s.personalBody("effort-personal"))
	s.f.setKey(t, userProvider.ID)
	op := s.createOperator(t, "org-"+uuid.NewString()[:8])
	s.mustPutOrgKey(t, op.ID, orgKeyFixture())
	logs := captureProviderAudit(t)

	// Both routes' admission slots are occupied: a valid Test is refused with a 429, so an invalid body
	// answering 400 proves it was refused before admission.
	releaseUser, _, _, ok := s.f.h.providerProbeLimiter.Acquire(s.f.user.String())
	if !ok {
		t.Fatal("could not occupy the owner's probe slot")
	}
	releaseAdmin, _, _, ok := s.f.h.providerProbeLimiter.Acquire("admin-test:" + op.ID)
	if !ok {
		t.Fatal("could not occupy the definition's probe slot")
	}
	if rec := bearerReqBody(s.f.router, http.MethodPost, testPathOf(userProvider), s.f.uzc, `{"effort":"high"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("control: user Test with a busy slot = %d %s, want 429", rec.Code, rec.Body.String())
	}
	if rec := s.adminDo(t, http.MethodPost, testRoute(op.ID), `{"effort":"high"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("control: admin Test with a busy slot = %d %s, want 429", rec.Code, rec.Body.String())
	}

	// A leaking value: the response must not echo what was submitted.
	const echoed = "zqechoedvaluezq"
	bodies := []string{
		`{"effort":"turbo"}`, `{"effort":"` + echoed + `"}`, `{"effort":"runtime"}`, `{"effort":"HIGH"}`, `{"effort":" high"}`,
		`{"effort":5}`, `{"effort":true}`, `{"effort":["high"]}`, `{"effort":{"level":"high"}}`,
		`{"effort":"high","extra":1}`, `{"level":"high"}`, `["high"]`, `"high"`, `not json`, `{"effort":"high"} {"effort":"low"}`,
		`{"effort":"` + strings.Repeat("a", 2000) + `"}`,
	}
	routes := []struct {
		name string
		do   func(body string) *httptest.ResponseRecorder
	}{
		{"user", func(body string) *httptest.ResponseRecorder {
			return bearerReqBody(s.f.router, http.MethodPost, testPathOf(userProvider), s.f.uzc, body)
		}},
		{"admin", func(body string) *httptest.ResponseRecorder {
			return s.adminDo(t, http.MethodPost, testRoute(op.ID), body)
		}},
	}
	for _, route := range routes {
		for _, body := range bodies {
			rec := route.do(body)
			var got struct {
				Error string `json:"error"`
			}
			if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Error != effortBadLevelMessage {
				t.Errorf("%s Test with body %.40q = %d %s, want 400 %q", route.name, body, rec.Code, rec.Body.String(), effortBadLevelMessage)
			}
			if strings.Contains(rec.Body.String(), echoed) || strings.Contains(rec.Body.String(), "turbo") {
				t.Errorf("%s Test echoed the submitted value: %s", route.name, rec.Body.String())
			}
		}
	}
	if n := len(gw.requests()); n != 0 {
		t.Errorf("gateway saw %d request(s) from refused bodies and 429s", n)
	}
	if ev := auditEvents(logs, "admin_test"); len(ev) != 0 {
		t.Errorf("admin_test audit lines = %v, want none: a refused body or a 429 is not an admitted Test", ev)
	}

	// Free the slots: the same Tests are admitted, and "" and null read as an omitted level.
	releaseUser()
	releaseAdmin()
	for _, body := range []string{"", `{}`, `{"effort":""}`, `{"effort":null}`} {
		if rec := bearerReqBody(s.f.router, http.MethodPost, testPathOf(userProvider), s.f.uzc, body); rec.Code != http.StatusOK {
			t.Errorf("user Test with body %q = %d %s, want 200", body, rec.Code, rec.Body.String())
		}
		out := decodeTestResult(t, s.adminDo(t, http.MethodPost, testRoute(op.ID), body))
		if out.EffortCheck.Outcome != "not_run" || out.EffortCheck.Reason != "level_required" {
			t.Errorf("admin Test with body %q: effort_check = %+v, want not_run / level_required", body, out.EffortCheck)
		}
	}
}

// The admin route has no preference to resolve: without a level the effort check is not_run with reason
// level_required (auth and tool still run, two gateway requests, no level and no source); with a level
// it is honoured. The audit line keeps auth_result and tool_result only.
func TestProviderTestEffortAdminRouteLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	gw := newEffortGateway(t, false)
	s.base = gw.srv.URL + "/anthropic"
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
	op := s.createOperator(t, "org-"+uuid.NewString()[:8])
	key := orgKeyFixture()
	s.mustPutOrgKey(t, op.ID, key)
	// The admin's own saved preference is not consulted for an organization key.
	s.admin.setEffortPref(t, false, "low")
	logs := captureProviderAudit(t)

	for _, body := range []string{"", `{}`, `{"effort":null}`, `{"effort":""}`} {
		before := len(gw.requests())
		out := decodeTestResult(t, s.adminDo(t, http.MethodPost, testRoute(op.ID), body))
		if out.Probe.AuthResult != "ok" || out.Probe.ToolResult != "passed" {
			t.Errorf("body %q: probe = %+v, want ok/passed", body, out.Probe)
		}
		wantEffortCheck(t, "body "+body, out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: "corp-haiku", Reason: "level_required"})
		if got := gw.kinds()[before:]; !slices.Equal(got, []string{"auth", "tool"}) {
			t.Errorf("body %q: gateway saw %v, want auth, tool", body, got)
		}
	}
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		before := len(gw.requests())
		out := decodeTestResult(t, s.adminDo(t, http.MethodPost, testRoute(op.ID), `{"effort":"`+level+`"}`))
		wantEffortCheck(t, level, out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: level, Model: "corp-haiku", Source: "requested"})
		if got := gw.kinds()[before:]; !slices.Equal(got, []string{"auth", "tool", "effort"}) || gw.sentLevel(t) != level {
			t.Errorf("%s: gateway saw %v carrying %q, want auth, tool, effort carrying the level", level, got, gw.sentLevel(t))
		}
	}

	// The audit line is unchanged: outcome, key identity and the two verdicts, nothing about effort.
	events := auditEvents(logs, "admin_test")
	if len(events) != 9 {
		t.Fatalf("admin_test audit lines = %d, want 9 (4 without a level, 5 with)", len(events))
	}
	for _, line := range events {
		if auditField(line, "outcome") != "probed_recorded" || auditField(line, "auth_result") != "ok" || auditField(line, "tool_result") != "passed" {
			t.Errorf("admin_test audit line = %s", line)
		}
		if strings.Contains(strings.ToLower(line), "effort") {
			t.Errorf("the audit line carries effort fields: %s", line)
		}
	}
	// Not stored either: the evidence row has the two verdicts and no effort column to hold one.
	if n := s.evidenceRows(t, op.ID); n != 1 {
		t.Errorf("evidence rows = %d, want the one latest row", n)
	}
}

// A Test whose auth step is rejected sends no effort request: the effort check is not_run with reason
// auth_not_ok, still carrying the level the handler asked for and where it came from, and the gateway
// saw the auth request alone. On the user route that level may come from the caller's preference.
func TestProviderTestEffortAuthRejectedIsNotRunLiveDB(t *testing.T) {
	t.Run("user route", func(t *testing.T) {
		f, gw, p, model := effortFixture(t, false)
		gw.rejectAuth(http.StatusUnauthorized)
		cases := []struct {
			name string
			pref string
			body string
			want apitypes.ProviderEffortCheckDTO
		}{
			{"requested level", "", `{"effort":"high"}`, apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "auth_not_ok", Level: "high", Model: model, Source: "requested"}},
			{"no level, built-in preference", "", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "auth_not_ok", Level: "medium", Model: model, Source: "builtin"}},
			{"no level, saved level preference", "xhigh", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "auth_not_ok", Level: "xhigh", Model: model, Source: "user_default"}},
			// A runtime-default preference sends no level at all, so the auth failure is not what it reports.
			{"no level, runtime preference", "runtime", "", apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "runtime_default", Model: model, Source: "user_default"}},
		}
		for _, c := range cases {
			f.setEffortPref(t, false, c.pref)
			before := len(gw.requests())
			out := decodeTestResult(t, bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, c.body))
			if out.Probe.AuthResult != "rejected" {
				t.Errorf("%s: auth_result = %q, want rejected", c.name, out.Probe.AuthResult)
			}
			wantEffortCheck(t, c.name, out.EffortCheck, c.want)
			if got := gw.kinds()[before:]; !slices.Equal(got, []string{"auth"}) {
				t.Errorf("%s: gateway saw %v, want exactly the auth request", c.name, got)
			}
		}
	})
	t.Run("admin route", func(t *testing.T) {
		s := newSharedFx(t, false)
		gw := newEffortGateway(t, false)
		s.base = gw.srv.URL + "/anthropic"
		s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
		op := s.createOperator(t, "org-"+uuid.NewString()[:8])
		s.mustPutOrgKey(t, op.ID, orgKeyFixture())
		gw.rejectAuth(http.StatusUnauthorized)

		out := decodeTestResult(t, s.adminDo(t, http.MethodPost, testRoute(op.ID), `{"effort":"high"}`))
		if out.Probe.AuthResult != "rejected" {
			t.Errorf("auth_result = %q, want rejected", out.Probe.AuthResult)
		}
		wantEffortCheck(t, "admin requested level", out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "auth_not_ok", Level: "high", Model: "corp-haiku", Source: "requested"})
		if got := gw.kinds(); !slices.Equal(got, []string{"auth"}) {
			t.Errorf("gateway saw %v, want exactly the auth request", got)
		}
	})
}

// A gateway that rejects the effort with the observed error shape is reported as rejected, and none of
// the gateway's text, nor the key, appears in a response, an audit line or a log record, on both routes.
func TestProviderTestEffortGatewayTextNeverLeaksLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	gw := newEffortGateway(t, false)
	s.base = gw.srv.URL + "/anthropic"
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
	userProvider := s.f.create(t, s.personalBody("effort-personal"))
	s.f.setKey(t, userProvider.ID)
	op := s.createOperator(t, "org-"+uuid.NewString()[:8])
	orgKey := orgKeyFixture()
	s.mustPutOrgKey(t, op.ID, orgKey)
	gw.refuseEffort(http.StatusBadRequest,
		`{"error":{"type":"invalid_request_error","message":"`+effortSentinelPrefix+`exception - unsupported reasoning_effort value: 'medium', expected one of ('`+effortSentinelList+`','high','low','off')"}}`)
	logs := captureProviderAudit(t)

	userRec := bearerReqBody(s.f.router, http.MethodPost, testPathOf(userProvider), s.f.uzc, `{"effort":"medium"}`)
	adminRec := s.adminDo(t, http.MethodPost, testRoute(op.ID), `{"effort":"medium"}`)
	wantEffortCheck(t, "user", decodeTestResult(t, userRec).EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "rejected", Level: "medium", Model: "corp-haiku", Source: "requested"})
	wantEffortCheck(t, "admin", decodeTestResult(t, adminRec).EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "rejected", Level: "medium", Model: "corp-haiku", Source: "requested"})

	// A refusal that is not an effort refusal is inconclusive and just as silent.
	gw.refuseEffort(http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"`+effortSentinelPrefix+` something else failed"}}`)
	inconclusiveRec := bearerReqBody(s.f.router, http.MethodPost, testPathOf(userProvider), s.f.uzc, `{"effort":"medium"}`)
	wantEffortCheck(t, "unrelated 400", decodeTestResult(t, inconclusiveRec).EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "inconclusive", Level: "medium", Model: "corp-haiku", Source: "requested"})

	// The observed shape with a quoted value that is not the level sent (F3 different-level control) is
	// inconclusive, on both routes, and just as silent.
	gw.refuseEffort(http.StatusBadRequest,
		`{"error":{"type":"invalid_request_error","message":"`+effortSentinelPrefix+`exception - unsupported reasoning_effort value: '`+effortSentinelValue+`', expected one of ('`+effortSentinelList+`','high','low','off')"}}`)
	diffUserRec := bearerReqBody(s.f.router, http.MethodPost, testPathOf(userProvider), s.f.uzc, `{"effort":"medium"}`)
	diffAdminRec := s.adminDo(t, http.MethodPost, testRoute(op.ID), `{"effort":"medium"}`)
	wantEffortCheck(t, "different-level user", decodeTestResult(t, diffUserRec).EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "inconclusive", Level: "medium", Model: "corp-haiku", Source: "requested"})
	wantEffortCheck(t, "different-level admin", decodeTestResult(t, diffAdminRec).EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "inconclusive", Level: "medium", Model: "corp-haiku", Source: "requested"})

	// Every response and the audit and log output (the admin_test line included) are scanned,
	// case-insensitively, for every sentinel and both keys.
	surfaces := map[string]string{
		"user response":                  userRec.Body.String(),
		"admin response":                 adminRec.Body.String(),
		"unrelated 400 response":         inconclusiveRec.Body.String(),
		"different-level user response":  diffUserRec.Body.String(),
		"different-level admin response": diffAdminRec.Body.String(),
		"audit and log output":           logs.String(),
	}
	for name, text := range surfaces {
		lower := strings.ToLower(text)
		for _, secret := range []string{effortSentinelPrefix, effortSentinelList, effortSentinelValue, strings.ToLower(testProviderKey), strings.ToLower(orgKey), "expected one of"} {
			if strings.Contains(lower, secret) {
				t.Errorf("%s carries %q: %s", name, secret, text)
			}
		}
	}
	// One admin_test line per admin Test: the observed-shape one and the different-level control.
	if len(auditEvents(logs, "admin_test")) != 2 {
		t.Errorf("admin_test audit lines = %v, want exactly two", auditEvents(logs, "admin_test"))
	}
}

// lowerProviderProbeResponseGrace sets the grace for one test and restores it. The restore is registered
// first, so it runs after every server the test started has been closed.
func lowerProviderProbeResponseGrace(t *testing.T, d time.Duration) {
	t.Helper()
	old := providerProbeResponseGrace
	providerProbeResponseGrace = d
	t.Cleanup(func() { providerProbeResponseGrace = old })
}

// serveOverHTTP serves the router on a real listener whose own WriteTimeout is writeTimeout, the way
// production's listener bounds a response. It is started after any grace was lowered, so its cleanup
// (a server Close) runs before the restore.
func serveOverHTTP(t *testing.T, router http.Handler, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(router)
	srv.Config.WriteTimeout = writeTimeout
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func overHTTP(t *testing.T, srv *httptest.Server, path, body string, mutate func(*http.Request)) (*http.Response, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	mutate(req)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	return resp, raw, err
}

// Three probe steps that each stay within the step timeout but together outlast two steps plus the
// grace must still be answered: the handler sizes its write deadline for three steps. The listener's
// own WriteTimeout is shorter than the probe; the step timeout is 1 s, the grace 100 ms, and the
// gateway takes 850 ms per step, so the Test lasts about 2.55 s: past the old two-step deadline (2.1 s)
// and inside the three-step one (3.1 s), with about 150 ms of slack per step and 0.5 s around each
// deadline. Both routes, with the result recorded.
func TestProviderTestEffortOutlastsTwoStepWriteDeadlineLiveDB(t *testing.T) {
	const (
		step  = 1000 * time.Millisecond
		grace = 100 * time.Millisecond
		// What the handler allowed before it sized its deadline for the effort step: two steps plus grace.
		oldDeadline = 2*step + grace
	)
	lowerProviderProbeResponseGrace(t, grace)

	s := newSharedFx(t, false)
	gw := newEffortGateway(t, false)
	s.base = gw.srv.URL + "/anthropic"
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, s.base)
	h := s.f.h
	h.providerProber = providers.NewProber(providers.ProbeConfig{
		Allowed:       func(u string) (string, bool) { return h.cfg.ProviderBaseURLAllowed(u) },
		AllowLoopback: true,
		StepTimeout:   step,
	})
	userProvider := s.f.create(t, s.personalBody("effort-personal"))
	s.f.setKey(t, userProvider.ID)
	op := s.createOperator(t, "org-"+uuid.NewString()[:8])
	s.mustPutOrgKey(t, op.ID, orgKeyFixture())
	gw.setDelay(850 * time.Millisecond)
	srv := serveOverHTTP(t, s.f.router, time.Second)

	t.Run("user route", func(t *testing.T) {
		start := time.Now()
		resp, raw, err := overHTTP(t, srv, testPathOf(userProvider), `{"effort":"high"}`, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+s.f.uzc)
		})
		took := time.Since(start)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("user Test over a listener with a 1 s WriteTimeout failed after %s: status %v, err %v", took, resp, err)
		}
		var out apitypes.ProviderTestResultDTO
		if err := strictUnmarshal(raw, &out); err != nil || out.Probe == nil || out.EffortCheck == nil ||
			out.EffortCheck.Outcome != "accepted" || out.EffortCheck.Level != "high" {
			t.Fatalf("body = %s (%v)", raw, err)
		}
		if took <= oldDeadline {
			t.Errorf("the Test took %s, want it to outlast the old two-step deadline %s (the gateway delays three steps)", took, oldDeadline)
		}
		var rows int
		if err := s.f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM model_provider_key_test_results WHERE provider_id = $1`, userProvider.ID).Scan(&rows); err != nil || rows != 1 {
			t.Errorf("evidence rows = %d, %v; want 1", rows, err)
		}
	})
	t.Run("admin route", func(t *testing.T) {
		start := time.Now()
		resp, raw, err := overHTTP(t, srv, testRoute(op.ID), `{"effort":"high"}`, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: s.admin.jwt}) //nolint:gosec // G124: test-only client cookie.
			r.Header.Set(auth.CSRFHeaderName, cliCSRFHeader(t, s.admin.jwt))
		})
		took := time.Since(start)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("admin Test over a listener with a 1 s WriteTimeout failed after %s: status %v, err %v", took, resp, err)
		}
		var out apitypes.ProviderTestResultDTO
		if err := strictUnmarshal(raw, &out); err != nil || out.Probe == nil || out.EffortCheck == nil ||
			out.EffortCheck.Outcome != "accepted" || out.EffortCheck.Level != "high" {
			t.Fatalf("body = %s (%v)", raw, err)
		}
		if took <= oldDeadline {
			t.Errorf("the Test took %s, want it to outlast the old two-step deadline %s", took, oldDeadline)
		}
		if n := s.evidenceRows(t, op.ID); n != 1 {
			t.Errorf("evidence rows = %d, want 1", n)
		}
	})
}

// The user route answers with the auth and tool results of its own invocation. A different result for
// the same (revision, key, key_rev) tuple written between this Test's write and its reread (a
// concurrent Test of the same key) is what the store then holds, but not what this response says, so
// the effort check it carries is never paired with another invocation's auth and tool.
func TestProviderTestResponseIsOwnInvocationNotRereadLiveDB(t *testing.T) {
	f, gw, p, _ := effortFixture(t, false)
	ctx := context.Background()
	row, err := f.h.q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{ID: uuid.MustParse(p.ID), UserID: f.user})
	if err != nil || !row.KeySecretID.Valid || !row.KeyEnablementRev.Valid {
		t.Fatalf("read the provider: %v", err)
	}
	fired := 0
	f.h.providerProbeAfterWrite = func() {
		fired++
		if err := f.h.q.UpsertProviderKeyTestResult(ctx, store.UpsertProviderKeyTestResultParams{
			ProviderID: row.ID, UserID: f.user, Revision: row.CurrentRevision,
			KeySecretID: uuid.UUID(row.KeySecretID.Bytes), KeyEnablementRev: row.KeyEnablementRev.Int64,
			AuthResult: "rejected", ToolResult: pgtype.Text{String: "not_run", Valid: true},
		}); err != nil {
			t.Errorf("overwrite the stored result: %v", err)
		}
	}
	start := time.Now()
	out := decodeTestResult(t, bearerReqBody(f.router, http.MethodPost, testPathOf(p), f.uzc, `{"effort":"high"}`))
	end := time.Now()
	if fired != 1 {
		t.Fatalf("the after-write seam fired %d times, want once", fired)
	}
	if out.Probe.AuthResult != "ok" || out.Probe.ToolResult != "passed" {
		t.Errorf("response probe = %+v, want this invocation's ok/passed, not the overwriting rejected/not_run", out.Probe)
	}
	if out.Probe.ProbedAt.Before(start.Add(-time.Second)) || out.Probe.ProbedAt.After(end.Add(time.Second)) {
		t.Errorf("probed_at %s is outside the request window %s..%s", out.Probe.ProbedAt, start, end)
	}
	wantEffortCheck(t, "own invocation", out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "corp-haiku", Source: "requested"})
	if got := gw.kinds(); !slices.Equal(got, []string{"auth", "tool", "effort"}) {
		t.Errorf("gateway saw %v", got)
	}
	var storedAuth, storedTool string
	if err := f.pool.QueryRow(ctx, `SELECT auth_result, tool_result FROM model_provider_key_test_results WHERE provider_id = $1`, p.ID).Scan(&storedAuth, &storedTool); err != nil {
		t.Fatal(err)
	}
	if storedAuth != "rejected" || storedTool != "not_run" {
		t.Errorf("stored result = %s/%s, want the overwriting rejected/not_run", storedAuth, storedTool)
	}
	// The stored read model still shows what is stored; only the Test response is this invocation's.
	rec := bearerReqBody(f.router, http.MethodGet, "/api/me/providers/"+p.ID, f.uzc, "")
	var env providerEnvelope
	if json.Unmarshal(rec.Body.Bytes(), &env) != nil || env.Provider.Probe == nil || env.Provider.Probe.AuthResult != "rejected" {
		t.Errorf("provider read = %s", rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("effort_check")) {
		t.Errorf("the effort check leaked into the stored provider read: %s", rec.Body.String())
	}
}
