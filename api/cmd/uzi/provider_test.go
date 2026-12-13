package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

const providerTestID = "11111111-1111-4111-8111-111111111111"

func ptrInt(n int) *int { return &n }

func providerFixture(name string) apitypes.ProviderDTO {
	return apitypes.ProviderDTO{
		ID: providerTestID, Name: name, Engine: "claude", Protocol: "anthropic_messages",
		BaseURL: "https://gw.example.com/anthropic", AuthStyle: "bearer", CurrentRevision: 1,
		ModelMap: apitypes.ModelMapDTO{
			Haiku:  apitypes.ModelEntryDTO{Model: "corp-haiku", ContextWindow: ptrInt(200000)},
			Sonnet: &apitypes.ModelEntryDTO{Model: "corp-sonnet"},
		},
	}
}

func enabledList(ps ...apitypes.ProviderDTO) apitypes.ProviderListDTO {
	return apitypes.ProviderListDTO{Enabled: true, Providers: ps, AllowedBaseURLs: []string{"https://gw.example.com/anthropic"}}
}

func TestProviderListTable(t *testing.T) {
	keyed := providerFixture("Corp")
	keyed.HasKey, keyed.KeyEnabled = true, true
	keyed.Probe = &apitypes.ProviderProbeDTO{AuthResult: "ok", ToolResult: "passed", ProbedAt: time.Now()}
	off := providerFixture("second")
	off.ID = "22222222-2222-4222-8222-222222222222"
	off.HasKey, off.KeyEnabled, off.Retired = true, false, true
	fc := &uzicli.FakeClient{ProviderList: enabledList(keyed, off)}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"NAME", "URL", "AUTH", "MODELS", "KEY", "TEST", "RETIRED",
		"Corp", "https://gw.example.com/anthropic", "haiku=corp-haiku:200000", "sonnet=corp-sonnet", "ok/passed", "disabled", "true"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}
}

func TestProviderListFeatureOff(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: apitypes.ProviderListDTO{}}
	out, _, code := runCLI(t, fakeEnv(fc), "provider", "list")
	if code != uzicli.ExitOK || !strings.Contains(out, "not enabled") || !strings.Contains(out, "UZI_PROVIDER_ALLOWED_BASE_URLS") {
		t.Errorf("off state: code %d, out %q", code, out)
	}
	// A script gets the structured off state, with arrays rather than null.
	out, _, code = runCLI(t, fakeEnv(fc), "--json", "provider", "list")
	var got map[string]any
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("json off state: code %d, out %q", code, out)
	}
	if got["enabled"] != false {
		t.Errorf("enabled = %v", got["enabled"])
	}
	if _, ok := got["providers"].([]any); !ok {
		t.Errorf("providers = %v, want an array", got["providers"])
	}
	if _, ok := got["allowed_base_urls"].([]any); !ok {
		t.Errorf("allowed_base_urls = %v, want an array", got["allowed_base_urls"])
	}
}

func TestProviderListEmptyShowsAllowedURLs(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList()}
	out, _, code := runCLI(t, fakeEnv(fc), "provider", "list")
	if code != uzicli.ExitOK || !strings.Contains(out, "uzi provider create") || !strings.Contains(out, "https://gw.example.com/anthropic") {
		t.Errorf("empty state: code %d, out %q", code, out)
	}
}

func TestProviderListJSON(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
	out, _, code := runCLI(t, fakeEnv(fc), "--json", "provider", "list")
	var got apitypes.ProviderListDTO
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || !got.Enabled || len(got.Providers) != 1 || got.Providers[0].Name != "corp" {
		t.Errorf("json list: code %d, out %q", code, out)
	}
}

func TestProviderCreateSendsMapAndHintsKey(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderResult: providerFixture("corp")}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "corp",
		"--base-url", "https://gw.example.com/anthropic",
		"--model", "haiku=corp-haiku:200000", "--model", "sonnet=corp-sonnet", "--model", "opus=arn:aws:bedrock:model/x:0")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	r := fc.LastProviderCreate
	if r == nil || r.Name != "corp" || r.AuthStyle != "bearer" || r.Engine != "claude" || r.Protocol != "anthropic_messages" || r.BaseURL != "https://gw.example.com/anthropic" {
		t.Fatalf("request = %+v", r)
	}
	if r.ModelMap.Haiku.Model != "corp-haiku" || r.ModelMap.Haiku.ContextWindow == nil || *r.ModelMap.Haiku.ContextWindow != 200000 {
		t.Errorf("haiku = %+v", r.ModelMap.Haiku)
	}
	if r.ModelMap.Sonnet == nil || r.ModelMap.Sonnet.Model != "corp-sonnet" || r.ModelMap.Sonnet.ContextWindow != nil {
		t.Errorf("sonnet = %+v", r.ModelMap.Sonnet)
	}
	// A trailing ":0" is part of a Bedrock-style model id, not a window.
	if r.ModelMap.Opus == nil || r.ModelMap.Opus.Model != "arn:aws:bedrock:model/x:0" || r.ModelMap.Opus.ContextWindow != nil {
		t.Errorf("opus = %+v", r.ModelMap.Opus)
	}
	if !strings.Contains(out, "web Settings") || !strings.Contains(out, "`uzi provider test corp`") {
		t.Errorf("create output lacks the key hint:\n%s", out)
	}
}

func TestProviderWarnsContextWindowOnClaudeNames(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderResult: providerFixture("corp")}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "corp",
		"--base-url", "https://gw.example.com/anthropic",
		"--model", "haiku=corp-haiku:200000", "--model", "sonnet=us.anthropic.Claude-sonnet-4-5:50000", "--model", "opus=claude-opus")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	const wantTail = "the Claude CLI may ignore the context window (configured or uzi's 200000 default) for model names it recognizes as Anthropic models, such as claude-sonnet-4-5 (measured at Claude Code 2.1.325)"
	if !strings.Contains(errOut, "warning: --model sonnet: "+wantTail) {
		t.Errorf("create stderr lacks the sonnet warning: %q", errOut)
	}
	// A claude-named model with no window warns too.
	if !strings.Contains(errOut, "warning: --model opus: "+wantTail) {
		t.Errorf("create stderr lacks the windowless opus warning: %q", errOut)
	}
	if strings.Contains(errOut, "--model haiku") {
		t.Errorf("warned for a non-claude name: %q", errOut)
	}
	if strings.Contains(errOut, "us.anthropic.Claude") || strings.Contains(errOut, "claude-opus") {
		t.Errorf("echoed an untrusted model name: %q", errOut)
	}
	fc = &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp")), ProviderResult: providerFixture("corp")}
	_, errOut, code = runCLI(t, fakeEnv(fc), "provider", "edit", providerTestID, "--model", "haiku=claude-haiku-4-5:100000")
	if code != uzicli.ExitOK || !strings.Contains(errOut, "warning: --model haiku: the Claude CLI may ignore the context window") {
		t.Errorf("edit: code %d stderr %q", code, errOut)
	}
	_, errOut, _ = runCLI(t, fakeEnv(fc), "provider", "edit", providerTestID, "--model", "haiku=corp-haiku:100000")
	if strings.Contains(errOut, "warning") {
		t.Errorf("warned for a non-claude name: %q", errOut)
	}
}

func TestProviderCreateRejectsBadFlags(t *testing.T) {
	base := []string{"provider", "create", "--name", "corp", "--base-url", "https://gw.example.com/anthropic"}
	cases := map[string][]string{
		"no haiku":         {"--model", "sonnet=x"},
		"no model":         {},
		"bad alias":        {"--model", "turbo=x"},
		"no equals":        {"--model", "haiku"},
		"duplicate":        {"--model", "haiku=a", "--model", "haiku=b"},
		"bad auth style":   {"--model", "haiku=a", "--auth-style", "basic"},
		"empty model name": {"--model", "haiku="},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			fc := &uzicli.FakeClient{ProviderResult: providerFixture("corp")}
			_, _, code := runCLI(t, fakeEnv(fc), append(append([]string{}, base...), extra...)...)
			if code != uzicli.ExitUsage {
				t.Errorf("exit = %d, want usage (%d)", code, uzicli.ExitUsage)
			}
			if fc.LastProviderCreate != nil {
				t.Errorf("a request was sent: %+v", fc.LastProviderCreate)
			}
		})
	}
	// name and base URL are required.
	fc := &uzicli.FakeClient{}
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "create", "--base-url", "https://x", "--model", "haiku=a"); code != uzicli.ExitUsage {
		t.Errorf("missing --name exit = %d", code)
	}
	if _, errOut, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "n", "--model", "haiku=a"); code != uzicli.ExitUsage || !strings.Contains(errOut, "uzi provider list --json") {
		t.Errorf("missing --base-url exit = %d, stderr %q", code, errOut)
	}
}

func TestProviderCreateHasNoKeyFlag(t *testing.T) {
	fc := &uzicli.FakeClient{}
	_, _, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "n", "--base-url", "https://x", "--model", "haiku=a", "--key", "sk-secret")
	if code == uzicli.ExitOK || fc.LastProviderCreate != nil {
		t.Errorf("a --key flag must not exist (code %d, sent %+v)", code, fc.LastProviderCreate)
	}
	provider := findCmd(newRootCmd(fakeEnv(fc)), "provider")
	for _, verb := range []string{"delete", "key"} {
		if findCmd(provider, verb) != nil {
			t.Errorf("provider %s must not exist", verb)
		}
	}
}

func TestProviderCreateSurfacesReason(t *testing.T) {
	fc := &uzicli.FakeClient{Err: &uzicli.ExitError{
		Code: uzicli.ExitUsage, Err: errors.New("the base URL is not one your operator allowed"), Reason: "provider_base_url_not_allowed",
	}}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "n", "--base-url", "https://x", "--model", "haiku=a")
	if code != uzicli.ExitUsage || !strings.Contains(errOut, "not one your operator allowed") || !strings.Contains(errOut, "provider_base_url_not_allowed") {
		t.Errorf("code %d, stderr %q", code, errOut)
	}
}

func TestProviderEdit(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("Corp")), ProviderResult: providerFixture("renamed")}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--name", "renamed", "--model", "haiku=h2")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	p := fc.LastProviderPatch
	if fc.LastProviderID != providerTestID || p == nil || p.Name == nil || *p.Name != "renamed" || p.ModelMap == nil || p.ModelMap.Haiku.Model != "h2" {
		t.Errorf("id %q patch %+v", fc.LastProviderID, p)
	}

	// Rename only leaves the model map alone.
	fc = &uzicli.FakeClient{ProviderList: enabledList(providerFixture("Corp")), ProviderResult: providerFixture("x")}
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "edit", providerTestID, "--name", "x"); code != uzicli.ExitOK || fc.LastProviderPatch.ModelMap != nil {
		t.Errorf("rename only: code %d patch %+v", code, fc.LastProviderPatch)
	}
}

func TestProviderEditRefusals(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--base-url", "https://elsewhere.example.com")
	if code != uzicli.ExitUsage || !strings.Contains(errOut, "web-only") || fc.LastProviderPatch != nil {
		t.Errorf("--base-url: code %d stderr %q", code, errOut)
	}
	_, errOut, code = runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--auth-style", "x_api_key")
	if code != uzicli.ExitUsage || !strings.Contains(errOut, "web-only") {
		t.Errorf("--auth-style: code %d stderr %q", code, errOut)
	}
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp"); code != uzicli.ExitUsage {
		t.Errorf("no change requested: exit %d", code)
	}
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--model", "sonnet=x"); code != uzicli.ExitUsage {
		t.Errorf("map without haiku: exit %d", code)
	}
}

func TestProviderTestPrintsBothResults(t *testing.T) {
	fc := &uzicli.FakeClient{
		ProviderList:  enabledList(providerFixture("corp")),
		ProviderProbe: &apitypes.ProviderProbeDTO{AuthResult: "ok", ToolResult: "not_supported", ProbedAt: time.Now()},
	}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "test", "CORP")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	if fc.LastProviderID != providerTestID || fc.ProviderTestCalls != 1 {
		t.Errorf("tested %q x%d", fc.LastProviderID, fc.ProviderTestCalls)
	}
	for _, want := range []string{"auth:  ok", "tools: not_supported", "No result certifies full compatibility"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}

	fc.ProviderProbe = &apitypes.ProviderProbeDTO{AuthResult: "rejected", ToolResult: "not_run"}
	out, _, _ = runCLI(t, fakeEnv(fc), "provider", "test", "corp")
	if !strings.Contains(out, "auth:  rejected") || !strings.Contains(out, "rejected the key") {
		t.Errorf("rejected output:\n%s", out)
	}

	out, _, code = runCLI(t, fakeEnv(fc), "--json", "provider", "test", "corp")
	var got struct {
		Name  string `json:"name"`
		Probe struct {
			AuthResult string `json:"auth_result"`
		} `json:"probe"`
	}
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || got.Name != "corp" || got.Probe.AuthResult != "rejected" {
		t.Errorf("json: code %d out %q", code, out)
	}
}

func TestProviderTestRateLimitedReason(t *testing.T) {
	// The shared fake error would fail the list too, so only TestProvider fails here.
	fc := &testFailingProbe{
		FakeClient: &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))},
		err:        &uzicli.ExitError{Code: uzicli.ExitUnreachable, Err: errors.New("too many provider tests; try again later"), Reason: "provider_probe_rate_limited"},
	}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "test", "corp")
	if code != uzicli.ExitUnreachable || !strings.Contains(errOut, "provider_probe_rate_limited") {
		t.Errorf("code %d stderr %q", code, errOut)
	}
}

// testFailingProbe fails only TestProvider so name resolution (a list) still succeeds.
type testFailingProbe struct {
	*uzicli.FakeClient
	err error
}

func (f *testFailingProbe) TestProvider(_ context.Context, _, _ string) (apitypes.ProviderTestResultDTO, error) {
	return apitypes.ProviderTestResultDTO{}, f.err
}

// The two fixed key-shape warning lines of `provider test` (PRD #4322 D38), spelled out in full
// so the tests do not recompute what the command prints.
const (
	keyShapeStructuralLine = "warning: up-to-date workers refuse cross-checks with this key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it; to use cross-check on this provider, replace the key in the web Settings.\n"
	keyShapeNumberOnlyLine = "warning: up-to-date workers refuse cross-checks with this key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it; to use cross-check on this provider, replace the key in the web Settings.\n"
)

func decodeJSONObject(t *testing.T, label, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%s: stdout is not a JSON object: %v\n%s", label, err, s)
	}
	return m
}

// withKeyShapeMember is plain plus exactly the key_shape_warning member.
func withKeyShapeMember(plain map[string]any, value string) map[string]any {
	out := make(map[string]any, len(plain)+1)
	for k, v := range plain {
		out[k] = v
	}
	out["key_shape_warning"] = value
	return out
}

// The warning is one fixed stderr line for the two known values in every output mode, and nothing
// at all for an absent or unknown value. Text and quiet stdout never change, and --json stdout
// gains exactly the one member, for known values only.
func TestProviderTestKeyShapeWarning(t *testing.T) {
	probe := &apitypes.ProviderProbeDTO{AuthResult: "ok", ToolResult: "passed", ProbedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	run := func(t *testing.T, flags []string, warning string) (string, string) {
		t.Helper()
		fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp")), ProviderProbe: probe, ProviderKeyShapeWarning: warning}
		out, errOut, code := runCLI(t, fakeEnv(fc), append(append([]string{}, flags...), "provider", "test", "corp")...)
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d with warning %q, stderr %q", code, warning, errOut)
		}
		return out, errOut
	}
	cases := []struct {
		name, value, wantStderr string
		known                   bool
	}{
		{"absent", "", "", false},
		{"structural_character", "structural_character", keyShapeStructuralLine, true},
		{"number_only", "number_only", keyShapeNumberOnlyLine, true},
		{"unknown", "unlisted_shape_zq81", "", false},
		{"case variant", "Number_Only", "", false},
		{"padded", " number_only", "", false},
	}
	for _, mode := range []struct {
		name  string
		flags []string
	}{{"text", nil}, {"json", []string{"--json"}}, {"quiet", []string{"--quiet"}}} {
		t.Run(mode.name, func(t *testing.T) {
			baseOut, baseErr := run(t, mode.flags, "")
			if baseErr != "" {
				t.Errorf("baseline stderr = %q, want empty", baseErr)
			}
			if (baseOut == "") != (mode.name == "quiet") {
				t.Fatalf("baseline stdout = %q: quiet must print nothing and the other modes must print the result", baseOut)
			}
			var basePlain map[string]any
			if mode.name == "json" {
				basePlain = decodeJSONObject(t, "baseline", baseOut)
				if _, ok := basePlain["key_shape_warning"]; ok {
					t.Fatalf("baseline carries a key_shape_warning member: %s", baseOut)
				}
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					out, errOut := run(t, mode.flags, tc.value)
					if errOut != tc.wantStderr {
						t.Errorf("stderr = %q, want exactly %q", errOut, tc.wantStderr)
					}
					if mode.name == "json" {
						want := basePlain
						if tc.known {
							want = withKeyShapeMember(basePlain, tc.value)
						}
						if got := decodeJSONObject(t, tc.name, out); !reflect.DeepEqual(got, want) {
							t.Errorf("json stdout = %v, want the plain object %v", got, want)
						}
					} else if out != baseOut {
						t.Errorf("stdout = %q, want the baseline %q", out, baseOut)
					}
					if !tc.known && tc.value != "" && (strings.Contains(out, tc.value) || strings.Contains(errOut, tc.value)) {
						t.Errorf("echoed the unknown value %q: stdout %q stderr %q", tc.value, out, errOut)
					}
				})
			}
		})
	}
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes of the log package.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// slogRecorder is a slog.Handler enabled from Debug up that keeps every record as one line:
// level, message, then each attribute with its group path.
type slogRecorder struct {
	sink   *syncBuffer
	prefix string
	attrs  []slog.Attr
}

func (h *slogRecorder) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelDebug }

func (h *slogRecorder) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Level.String() + " " + r.Message)
	for _, a := range h.attrs {
		b.WriteString(" " + a.Key + "=" + a.Value.String())
	}
	r.Attrs(func(a slog.Attr) bool {
		b.WriteString(" " + h.prefix + a.Key + "=" + a.Value.String())
		return true
	})
	b.WriteString("\n")
	_, err := h.sink.Write([]byte(b.String()))
	return err
}

func (h *slogRecorder) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = append([]slog.Attr(nil), h.attrs...)
	for _, a := range as {
		a.Key = h.prefix + a.Key
		c.attrs = append(c.attrs, a)
	}
	return &c
}

func (h *slogRecorder) WithGroup(name string) slog.Handler {
	c := *h
	c.prefix = h.prefix + name + "."
	return &c
}

// providerTestServer serves the two routes `provider test` calls and counts every request by
// method and path. A request to any other route is recorded in other and answered 404.
type providerTestServer struct {
	mu       sync.Mutex
	counts   map[string]int
	other    []string
	listBody string
	testPath string
	testBody string
}

func (s *providerTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.EscapedPath()
	s.mu.Lock()
	s.counts[key]++
	listBody, testPath, testBody := s.listBody, s.testPath, s.testBody
	known := key == "GET /api/me/providers" || key == "POST "+testPath
	if !known {
		s.other = append(s.other, key)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch key {
	case "GET /api/me/providers":
		_, _ = w.Write([]byte(listBody))
	case "POST " + testPath:
		_, _ = w.Write([]byte(testBody))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}
}

func (s *providerTestServer) setTestBody(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testBody = body
}

func (s *providerTestServer) snapshot() (map[string]int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[string]int, len(s.counts))
	for k, v := range s.counts {
		counts[k] = v
	}
	return counts, append([]string(nil), s.other...)
}

// providerCLIRun is everything one `provider test` invocation emitted on its four channels.
type providerCLIRun struct{ stdout, stderr, logged, slogged string }

// `provider test` drives a real HTTP client against the two routes it calls. The key-shape warning
// is a server-supplied string, so an unknown value (and an unknown member) must leave stdout,
// stderr, the log package's sink and the slog default handler byte-identical to a response with no
// warning, and a known value must add only its one fixed stderr line (and, with --json, its one
// member). Every comparison is against a baseline invocation, after a control step proves each
// sink catches its own writes.
func TestProviderTestKeyShapeWarningHTTPLogSafety(t *testing.T) {
	logBuf := &syncBuffer{}
	slogBuf := &syncBuffer{}
	prevSlog, prevW, prevFlags := slog.Default(), log.Writer(), log.Flags()
	// slog.SetDefault with a non-default handler also redirects the log package, so the log sink
	// is installed after it. The cleanup keeps the same order for the same reason: slog is restored
	// first, because restoring a non-default previous slog logger would rewrite the log writer and
	// flags, which are then restored after it.
	slog.SetDefault(slog.New(&slogRecorder{sink: slogBuf}))
	log.SetOutput(logBuf)
	log.SetFlags(0)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevW)
		log.SetFlags(prevFlags)
	})

	log.Print("ctl-log-marker")
	slog.Debug("ctl-slog-marker")
	if got := logBuf.String(); !strings.Contains(got, "ctl-log-marker") || strings.Contains(got, "ctl-slog-marker") {
		t.Fatalf("control: log sink = %q, want only the log marker", got)
	}
	if got := slogBuf.String(); !strings.Contains(got, "ctl-slog-marker") || strings.Contains(got, "ctl-log-marker") {
		t.Fatalf("control: slog sink = %q, want only the slog marker", got)
	}
	logBuf.Reset()
	slogBuf.Reset()

	target := providerFixture("corp")
	target.HasKey, target.KeyEnabled = true, true
	list, err := json.Marshal(enabledList(target))
	if err != nil {
		t.Fatal(err)
	}
	srv := &providerTestServer{
		counts:   map[string]int{},
		listBody: string(list),
		testPath: "/api/me/providers/" + providerTestID + "/test",
	}
	hs := httptest.NewServer(srv)
	defer hs.Close()

	wantRequests := map[string]int{"GET /api/me/providers": 1, "POST " + srv.testPath: 1}
	invoke := func(t *testing.T, body string, flags ...string) providerCLIRun {
		t.Helper()
		srv.setTestBody(body)
		logBuf.Reset()
		slogBuf.Reset()
		before, _ := srv.snapshot()
		env := fakeEnv(uzicli.NewHTTPClient(uzicli.Settings{URL: hs.URL, Token: "test"}))
		out, errOut, code := runCLI(t, env, append(append([]string{}, flags...), "provider", "test", providerTestID)...)
		after, other := srv.snapshot()
		got := providerCLIRun{out, errOut, logBuf.String(), slogBuf.String()}
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d, stderr %q, stdout %q", code, errOut, out)
		}
		delta := map[string]int{}
		for k, v := range after {
			if d := v - before[k]; d != 0 {
				delta[k] = d
			}
		}
		if !reflect.DeepEqual(delta, wantRequests) {
			t.Fatalf("requests = %v, want exactly %v", delta, wantRequests)
		}
		if len(other) != 0 {
			t.Fatalf("requests to other routes: %v", other)
		}
		return got
	}

	probe := map[string]any{"auth_result": "ok", "tool_result": "passed", "probed_at": "2026-01-01T00:00:00Z"}
	marshal := func(v map[string]any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	entropy := make([]byte, 8)
	if _, err := rand.Read(entropy); err != nil {
		t.Fatal(err)
	}
	sentinel := "zq" + hex.EncodeToString(entropy)

	for _, mode := range []struct {
		name  string
		flags []string
	}{{"text", nil}, {"json", []string{"--json"}}} {
		t.Run(mode.name, func(t *testing.T) {
			base := invoke(t, marshal(map[string]any{"probe": probe}), mode.flags...)
			if base.stdout == "" {
				t.Fatalf("baseline printed nothing on stdout")
			}
			var basePlain map[string]any
			if mode.name == "json" {
				basePlain = decodeJSONObject(t, "baseline", base.stdout)
			}
			// sameChannels compares every channel in got that must not move against base.
			sameChannels := func(t *testing.T, got providerCLIRun, includeStdout, includeStderr bool) {
				t.Helper()
				if includeStdout && got.stdout != base.stdout {
					t.Errorf("stdout = %q, want the baseline %q", got.stdout, base.stdout)
				}
				if includeStderr && got.stderr != base.stderr {
					t.Errorf("stderr = %q, want the baseline %q", got.stderr, base.stderr)
				}
				if got.logged != base.logged {
					t.Errorf("log package sink = %q, want the baseline %q", got.logged, base.logged)
				}
				if got.slogged != base.slogged {
					t.Errorf("slog handler records = %q, want the baseline %q", got.slogged, base.slogged)
				}
			}

			t.Run("unknown value and member", func(t *testing.T) {
				body := marshal(map[string]any{"probe": probe, "key_shape_warning": sentinel, "extra_member": sentinel})
				got := invoke(t, body, mode.flags...)
				sameChannels(t, got, true, true)
				for label, ch := range map[string]string{"stdout": got.stdout, "stderr": got.stderr, "log package sink": got.logged, "slog handler records": got.slogged} {
					if strings.Contains(ch, sentinel) {
						t.Errorf("%s carries the server's sentinel: %q", label, ch)
					}
				}
			})

			for _, tc := range []struct{ value, line string }{
				{"structural_character", keyShapeStructuralLine},
				{"number_only", keyShapeNumberOnlyLine},
			} {
				t.Run(tc.value, func(t *testing.T) {
					got := invoke(t, marshal(map[string]any{"probe": probe, "key_shape_warning": tc.value}), mode.flags...)
					sameChannels(t, got, mode.name != "json", false)
					if want := base.stderr + tc.line; got.stderr != want {
						t.Errorf("stderr = %q, want the baseline plus the fixed line, %q", got.stderr, want)
					}
					if mode.name == "json" {
						if gotObj, want := decodeJSONObject(t, tc.value, got.stdout), withKeyShapeMember(basePlain, tc.value); !reflect.DeepEqual(gotObj, want) {
							t.Errorf("json stdout = %v, want the plain object plus the one member, %v", gotObj, want)
						}
					}
				})
			}
		})
	}
}

func TestProviderRetire(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp")), ProviderResult: providerFixture("corp")}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "retire", "Corp")
	if code != uzicli.ExitOK || fc.ProviderRetireCalls != 1 || fc.LastProviderID != providerTestID || !strings.Contains(out, "Retired") {
		t.Errorf("code %d calls %d id %q out %q err %q", code, fc.ProviderRetireCalls, fc.LastProviderID, out, errOut)
	}
}

func TestProviderNameOrIDResolution(t *testing.T) {
	other := providerFixture("Other")
	other.ID = "33333333-3333-4333-8333-333333333333"
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("Corp-GW"), other), ProviderResult: providerFixture("x")}

	// Case-insensitive name.
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "retire", "cOrP-gw"); code != uzicli.ExitOK || fc.LastProviderID != providerTestID {
		t.Errorf("name: code %d id %q", code, fc.LastProviderID)
	}
	// Exact id picks the matching row, not the first.
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "retire", other.ID); code != uzicli.ExitOK || fc.LastProviderID != other.ID {
		t.Errorf("id: code %d id %q", code, fc.LastProviderID)
	}
	// Unknown: not found, and nothing written.
	before := fc.ProviderRetireCalls
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "retire", "nope")
	if code != uzicli.ExitNotFound || fc.ProviderRetireCalls != before || !strings.Contains(errOut, "uzi provider list") {
		t.Errorf("unknown: code %d stderr %q", code, errOut)
	}
	// Feature off: a distinct, readable refusal.
	off := &uzicli.FakeClient{}
	_, errOut, code = runCLI(t, fakeEnv(off), "provider", "retire", "corp")
	if code != uzicli.ExitConflict || !strings.Contains(errOut, "not enabled") {
		t.Errorf("off: code %d stderr %q", code, errOut)
	}
}

func TestProviderRetiredReasonSurfaced(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
	fcw := &testFailingRetire{FakeClient: fc, err: &uzicli.ExitError{Code: uzicli.ExitConflict, Err: errors.New("the provider is retired"), Reason: "provider_retired"}}
	_, errOut, code := runCLI(t, fakeEnv(fcw), "provider", "retire", "corp")
	if code != uzicli.ExitConflict || !strings.Contains(errOut, "provider_retired") {
		t.Errorf("code %d stderr %q", code, errOut)
	}
}

type testFailingRetire struct {
	*uzicli.FakeClient
	err error
}

func (f *testFailingRetire) RetireProvider(_ context.Context, _ string) (apitypes.ProviderDTO, error) {
	return apitypes.ProviderDTO{}, f.err
}

// A provider name is user-authored text: control sequences and bidi overrides must not reach
// the terminal raw from any verb's output.
func TestProviderUnsafeNameNeverReachesTerminalRaw(t *testing.T) {
	hostile := providerFixture(hostileANSI + hostileBidi)
	hostile.BaseURL = "https://gw.example.com/" + hostileANSI
	hostile.ModelMap.Haiku.Model = "m" + hostileANSI
	hostile.Probe = &apitypes.ProviderProbeDTO{AuthResult: "ok" + hostileANSI, ToolResult: hostileBidi}
	list := enabledList(hostile)
	list.AllowedBaseURLs = []string{"https://gw.example.com/" + hostileANSI}

	check := func(label, out string) {
		t.Helper()
		for _, bad := range []string{"\x1b", "\u202e"} {
			if strings.Contains(out, bad) {
				t.Errorf("%s output carries raw %q: %q", label, bad, out)
			}
		}
	}
	fc := &uzicli.FakeClient{ProviderList: list, ProviderResult: hostile, ProviderProbe: hostile.Probe}
	out, errOut, _ := runCLI(t, fakeEnv(fc), "provider", "list")
	check("list", out+errOut)
	out, errOut, _ = runCLI(t, fakeEnv(fc), "provider", "test", providerTestID)
	check("test", out+errOut)
	out, errOut, _ = runCLI(t, fakeEnv(fc), "provider", "retire", providerTestID)
	check("retire", out+errOut)
	out, errOut, _ = runCLI(t, fakeEnv(fc), "provider", "create", "--name", "n", "--base-url", "https://x", "--model", "haiku=a")
	check("create", out+errOut)
	out, errOut, _ = runCLI(t, fakeEnv(fc), "provider", "edit", providerTestID, "--name", "z")
	check("edit", out+errOut)
	empty := &uzicli.FakeClient{ProviderList: apitypes.ProviderListDTO{Enabled: true, AllowedBaseURLs: list.AllowedBaseURLs}}
	out, errOut, _ = runCLI(t, fakeEnv(empty), "provider", "list")
	check("empty list", out+errOut)
	// An unknown name echoed in the not-found error is user-typed text too.
	_, errOut, _ = runCLI(t, fakeEnv(fc), "provider", "retire", hostileANSI)
	check("not found", errOut)
}

func TestParseModelFlagsContextWindowSuffix(t *testing.T) {
	mm, err := parseModelFlags([]string{"haiku=corp:model", "sonnet=bedrock-v1:0", "opus=big:200000"})
	if err != nil {
		t.Fatal(err)
	}
	if mm.Haiku.Model != "corp:model" || mm.Haiku.ContextWindow != nil {
		t.Fatalf("haiku = %+v", mm.Haiku)
	}
	if mm.Sonnet.Model != "bedrock-v1:0" || mm.Sonnet.ContextWindow != nil {
		t.Fatalf("sonnet = %+v", mm.Sonnet)
	}
	if mm.Opus.Model != "big" || mm.Opus.ContextWindow == nil || *mm.Opus.ContextWindow != 200000 {
		t.Fatalf("opus = %+v", mm.Opus)
	}
	_, err = parseModelFlags([]string{"haiku=corp:99999999999999999999999"})
	var ee *uzicli.ExitError
	if !errors.As(err, &ee) || ee.Code != uzicli.ExitUsage {
		t.Fatalf("overflowing window: err = %v", err)
	}
}

func TestProviderUseSelectsByNameAndID(t *testing.T) {
	keyed := providerFixture("Corp GW")
	keyed.HasKey, keyed.KeyEnabled = true, true
	fc := &uzicli.FakeClient{ProviderList: enabledList(keyed)}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", "corp gw")
	if code != uzicli.ExitOK || fc.ProviderSourceCalls != 1 || fc.LastProviderSource == nil || *fc.LastProviderSource != providerTestID {
		t.Fatalf("by name: code %d calls %d sent %v stderr %q", code, fc.ProviderSourceCalls, fc.LastProviderSource, errOut)
	}
	if !strings.Contains(out, `use provider "Corp GW"`) {
		t.Errorf("output = %q", out)
	}
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "use", providerTestID); code != uzicli.ExitOK || fc.ProviderSourceCalls != 2 {
		t.Errorf("by id: code %d calls %d", code, fc.ProviderSourceCalls)
	}
	out, _, code = runCLI(t, fakeEnv(fc), "--json", "provider", "use", "corp gw")
	var got struct {
		ID   *string `json:"claude_provider_id"`
		Name *string `json:"name"`
	}
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || got.ID == nil || *got.ID != providerTestID || got.Name == nil || *got.Name != "Corp GW" {
		t.Errorf("json: code %d out %q", code, out)
	}
}

func TestProviderUseNoneClears(t *testing.T) {
	fc := &uzicli.FakeClient{}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", "--none", "--engine", "claude")
	if code != uzicli.ExitOK || !fc.ProviderSourceSet || fc.LastProviderSource != nil || fc.ProviderSourceCalls != 1 {
		t.Fatalf("code %d set=%v sent=%v stderr %q", code, fc.ProviderSourceSet, fc.LastProviderSource, errOut)
	}
	if !strings.Contains(out, "Anthropic directly") {
		t.Errorf("output = %q", out)
	}
	out, _, code = runCLI(t, fakeEnv(fc), "--json", "provider", "use", "--none", "--engine", "claude")
	if code != uzicli.ExitOK || !strings.Contains(out, `"claude_provider_id": null`) && !strings.Contains(out, `"claude_provider_id":null`) {
		t.Errorf("json: code %d out %q", code, out)
	}
}

func TestProviderUseArgumentErrors(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
	for _, args := range [][]string{{"provider", "use"}, {"provider", "use", "corp", "--none"}, {"provider", "use", "a", "b"}} {
		if _, _, code := runCLI(t, fakeEnv(fc), args...); code != uzicli.ExitUsage || fc.ProviderSourceCalls != 0 {
			t.Errorf("%v: code %d calls %d, want usage and no write", args, code, fc.ProviderSourceCalls)
		}
	}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", "nope")
	if code != uzicli.ExitNotFound || fc.ProviderSourceCalls != 0 || !strings.Contains(errOut, "uzi provider list") {
		t.Errorf("unknown: code %d stderr %q", code, errOut)
	}
}

// A provider the list already shows is unusable is refused before any write, naming the fix.
func TestProviderUseRefusesUnusableBeforeWrite(t *testing.T) {
	retired := providerFixture("old")
	retired.HasKey, retired.KeyEnabled, retired.Retired = true, true, true
	keyless := providerFixture("bare")
	keyless.ID = "22222222-2222-4222-8222-222222222222"
	disabled := providerFixture("off")
	disabled.ID = "33333333-3333-4333-8333-333333333333"
	disabled.HasKey = true
	fc := &uzicli.FakeClient{ProviderList: enabledList(retired, keyless, disabled)}
	for name, want := range map[string]string{"old": "retired", "bare": "no key", "off": "key disabled"} {
		_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", name)
		if code != uzicli.ExitConflict || !strings.Contains(errOut, want) {
			t.Errorf("%s: code %d stderr %q, want conflict naming %q", name, code, errOut, want)
		}
	}
	// A fixable refusal names the retry command with the provider's id (safe to paste).
	if _, errOut, _ := runCLI(t, fakeEnv(fc), "provider", "use", "bare"); !strings.Contains(errOut, "uzi provider use "+keyless.ID) {
		t.Errorf("keyless refusal lacks the retry command: %q", errOut)
	}
	if fc.ProviderSourceCalls != 0 {
		t.Errorf("an unusable provider reached the server %d times", fc.ProviderSourceCalls)
	}
}

// The server's typed refusal (for example a base URL no longer on the allowlist, which the list
// cannot show) keeps its exit code, shows its cause and reason, and names the next step.
func TestProviderUseServerRefusalMapped(t *testing.T) {
	keyed := providerFixture("corp")
	keyed.HasKey, keyed.KeyEnabled = true, true
	fc := &uzicli.FakeClient{ProviderList: enabledList(keyed)}
	fw := &testFailingSource{FakeClient: fc, err: &uzicli.ExitError{Code: uzicli.ExitConflict,
		Err:    errors.New("the provider cannot be the Claude source: its base URL is not on the operator allowlist"),
		Reason: "provider_source_unusable"}}
	_, errOut, code := runCLI(t, fakeEnv(fw), "provider", "use", "corp")
	for _, want := range []string{"not on the operator allowlist", "provider_source_unusable", "pick another provider"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q: %q", want, errOut)
		}
	}
	if code != uzicli.ExitConflict {
		t.Errorf("code = %d, want conflict", code)
	}
	// An unrelated typed error passes through with its reason appended.
	fw.err = &uzicli.ExitError{Code: uzicli.ExitNotFound, Err: errors.New("provider not found"), Reason: "provider_not_found"}
	_, errOut, code = runCLI(t, fakeEnv(fw), "provider", "use", "corp")
	if code != uzicli.ExitNotFound || !strings.Contains(errOut, "provider_not_found") {
		t.Errorf("not found: code %d stderr %q", code, errOut)
	}
}

type testFailingSource struct {
	*uzicli.FakeClient
	err error
}

func (f *testFailingSource) SetClaudeProviderSource(_ context.Context, _ *string) (*string, error) {
	return nil, f.err
}

// The provider name is user-authored text: it must not reach the terminal raw from use.
func TestProviderUseNameNeverReachesTerminalRaw(t *testing.T) {
	hostile := providerFixture(hostileANSI + hostileBidi)
	hostile.HasKey, hostile.KeyEnabled = true, true
	fc := &uzicli.FakeClient{ProviderList: enabledList(hostile)}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "use", providerTestID)
	if code != uzicli.ExitOK {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, '\u202e') {
		t.Errorf("raw control or bidi in output: %q", out)
	}
}

const providerEffortCaveatLine = "A pass means only that the gateway accepted this one request; it may ignore effort, or behave differently for another model, a run override or a subagent."

func effortTestFake(ec *apitypes.ProviderEffortCheckDTO) *uzicli.FakeClient {
	return &uzicli.FakeClient{
		ProviderList:        enabledList(providerFixture("corp")),
		ProviderProbe:       &apitypes.ProviderProbeDTO{AuthResult: "ok", ToolResult: "passed", ProbedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		ProviderEffortCheck: ec,
	}
}

func TestProviderTestEffortFlagPassesLevel(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		fc := effortTestFake(nil)
		_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "test", "corp", "--effort", level)
		if code != uzicli.ExitOK || fc.ProviderTestCalls != 1 || fc.LastProviderTestEffort != level {
			t.Errorf("--effort %s: code %d calls %d effort %q stderr %q", level, code, fc.ProviderTestCalls, fc.LastProviderTestEffort, errOut)
		}
	}
	fc := effortTestFake(nil)
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "test", "corp"); code != uzicli.ExitOK || fc.ProviderTestCalls != 1 || fc.LastProviderTestEffort != "" {
		t.Errorf("no --effort: code %d calls %d effort %q, want an empty level", code, fc.ProviderTestCalls, fc.LastProviderTestEffort)
	}
}

func TestProviderTestEffortFlagInvalidIsUsageError(t *testing.T) {
	for _, bad := range []string{"runtime", "HIGH", "ultra", "", " high", "high" + hostileANSI + hostileBidi} {
		fc := effortTestFake(nil)
		out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "test", "corp", "--effort", bad)
		if code != uzicli.ExitUsage {
			t.Errorf("--effort %q: exit %d, want usage (stderr %q)", bad, code, errOut)
		}
		if fc.ProviderTestCalls != 0 || fc.LastProviderID != "" {
			t.Errorf("--effort %q: a request was made (calls %d, id %q)", bad, fc.ProviderTestCalls, fc.LastProviderID)
		}
		if !strings.Contains(errOut, "low, medium, high, xhigh, max") {
			t.Errorf("--effort %q: stderr %q does not name the allowed levels", bad, errOut)
		}
		for _, ch := range []string{"\x1b", "\u202e"} {
			if strings.Contains(out+errOut, ch) {
				t.Errorf("--effort %q: raw %q reached the terminal: %q", bad, ch, out+errOut)
			}
		}
	}
}

func TestProviderTestEffortTextOutput(t *testing.T) {
	cases := []struct {
		name string
		ec   *apitypes.ProviderEffortCheckDTO
		want string
	}{
		{"accepted", &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "corp-haiku", Source: "requested"}, "effort: accepted (high, model corp-haiku)"},
		{"rejected", &apitypes.ProviderEffortCheckDTO{Outcome: "rejected", Level: "max", Model: "corp-haiku", Source: "user_default"}, "effort: rejected (max, model corp-haiku)"},
		{"inconclusive", &apitypes.ProviderEffortCheckDTO{Outcome: "inconclusive", Level: "low", Model: "corp-haiku", Source: "builtin"}, "effort: inconclusive (low, model corp-haiku)"},
		{"runtime default", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "runtime_default"}, "Effort check not run: Runtime default (no effort level is sent)"},
		{"auth not ok", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "auth_not_ok"}, "Effort check not run: authentication did not succeed"},
		{"level required", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "level_required"}, "Effort check not run: this provider is tested only with an explicit level (pass --effort)"},
		{"model effort off", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "model_effort_off", Model: "corp-haiku"}, "Effort check not run: this provider model sets effort off (no effort level is sent)"},
		{"no wire value", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "no_wire_value", Level: "max"}, "Effort check not run: this gateway has no effort value to send for this level"},
		{"not run with no reason", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run"}, "Effort check not run"},
		{"old server", nil, "effort: not reported by this server"},
		{"unknown outcome", &apitypes.ProviderEffortCheckDTO{Outcome: "zqoutcome", Level: "high", Model: "m"}, "effort: unrecognised"},
		{"unknown reason", &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "zqreason"}, "Effort check not run: reason not recognised"},
		{"unknown level", &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "zqlevel", Model: "m"}, "effort: accepted (unrecognised level, model m)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, errOut, code := runCLI(t, fakeEnv(effortTestFake(tc.ec)), "provider", "test", "corp")
			if code != uzicli.ExitOK || errOut != "" {
				t.Fatalf("exit %d stderr %q", code, errOut)
			}
			lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			wantTail := []string{tc.want, providerEffortCaveatLine, "No result certifies full compatibility with its engine."}
			if len(lines) < 5 || !reflect.DeepEqual(lines[len(lines)-3:], wantTail) {
				t.Errorf("output tail = %q, want %q (full output %q)", lines[max(0, len(lines)-3):], wantTail, out)
			}
			if lines[1] != "auth:  ok" || lines[2] != "tools: passed" {
				t.Errorf("auth/tools lines moved: %q", lines)
			}
			for _, secret := range []string{"zqoutcome", "zqreason", "zqlevel"} {
				if strings.Contains(out, secret) {
					t.Errorf("echoed the unknown value %q: %q", secret, out)
				}
			}
		})
	}

	// The model is cell-sanitised: control sequences never reach the terminal raw.
	ec := &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "m" + hostileANSI + hostileBidi}
	out, _, _ := runCLI(t, fakeEnv(effortTestFake(ec)), "provider", "test", "corp")
	for _, bad := range []string{"\x1b", "\u202e"} {
		if strings.Contains(out, bad) {
			t.Errorf("model carried raw %q: %q", bad, out)
		}
	}
}

func TestProviderTestEffortQuietPrintsNothing(t *testing.T) {
	ec := &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "corp-haiku"}
	out, errOut, code := runCLI(t, fakeEnv(effortTestFake(ec)), "--quiet", "provider", "test", "corp")
	if code != uzicli.ExitOK || out != "" || errOut != "" {
		t.Errorf("quiet: code %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestProviderTestEffortJSON(t *testing.T) {
	effortOf := func(t *testing.T, ec *apitypes.ProviderEffortCheckDTO) (map[string]any, string) {
		t.Helper()
		out, errOut, code := runCLI(t, fakeEnv(effortTestFake(ec)), "--json", "provider", "test", "corp")
		if code != uzicli.ExitOK || errOut != "" {
			t.Fatalf("exit %d stderr %q", code, errOut)
		}
		obj := decodeJSONObject(t, "effort json", out)
		got, _ := obj["effort_check"].(map[string]any)
		return got, out
	}

	got, _ := effortOf(t, &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "corp-haiku", Source: "user_default"})
	if want := map[string]any{"outcome": "accepted", "level": "high", "model": "corp-haiku", "source": "user_default"}; !reflect.DeepEqual(got, want) {
		t.Errorf("accepted: effort_check = %v, want %v", got, want)
	}
	got, _ = effortOf(t, &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "low", Model: "corp-haiku", Source: "provider_model"})
	if want := map[string]any{"outcome": "accepted", "level": "low", "model": "corp-haiku", "source": "provider_model"}; !reflect.DeepEqual(got, want) {
		t.Errorf("provider_model: effort_check = %v, want %v", got, want)
	}
	got, _ = effortOf(t, &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "model_effort_off", Model: "corp-haiku"})
	if want := map[string]any{"outcome": "not_run", "model": "corp-haiku", "reason": "model_effort_off"}; !reflect.DeepEqual(got, want) {
		t.Errorf("model_effort_off: effort_check = %v, want %v", got, want)
	}
	got, _ = effortOf(t, &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "runtime_default"})
	if want := map[string]any{"outcome": "not_run", "reason": "runtime_default"}; !reflect.DeepEqual(got, want) {
		t.Errorf("not_run: effort_check = %v, want %v", got, want)
	}

	// An older server sends no member: the member is absent, not null.
	_, out := effortOf(t, nil)
	if _, present := decodeJSONObject(t, "nil", out)["effort_check"]; present {
		t.Errorf("nil effort check still printed a member: %s", out)
	}

	// Unknown vocabulary is dropped and never printed raw.
	_, out = effortOf(t, &apitypes.ProviderEffortCheckDTO{Outcome: "zqoutcome", Level: "high", Reason: "zqreason", Source: "zqsource"})
	if _, present := decodeJSONObject(t, "unknown outcome", out)["effort_check"]; present {
		t.Errorf("unknown outcome kept the member: %s", out)
	}
	got, out = effortOf(t, &apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Reason: "zqreason", Source: "zqsource", Level: "zqlevel"})
	if want := map[string]any{"outcome": "not_run"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unknown reason/source/level: effort_check = %v, want %v", got, want)
	}
	for _, secret := range []string{"zqoutcome", "zqreason", "zqsource", "zqlevel"} {
		if strings.Contains(out, secret) {
			t.Errorf("--json echoed the unknown value %q: %s", secret, out)
		}
	}
}

// effortedProvider is a Claude provider whose haiku entry pins off and whose sonnet entry pins a level.
func effortedProvider(name string) apitypes.ProviderDTO {
	d := providerFixture(name)
	d.ModelMap.Haiku.Effort = "off"
	d.ModelMap.Sonnet.Effort = "high"
	return d
}

func TestProviderCreateSendsModelEfforts(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderResult: effortedProvider("corp")}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "corp",
		"--base-url", "https://gw.example.com/anthropic",
		"--model", "haiku=corp-haiku:200000", "--model", "sonnet=corp-sonnet", "--model", "opus=corp-opus",
		"--model-effort", "haiku=off", "--model-effort", "Sonnet=high")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	r := fc.LastProviderCreate
	if r == nil || r.ModelMap.Haiku.Effort != "off" || r.ModelMap.Sonnet == nil || r.ModelMap.Sonnet.Effort != "high" || r.ModelMap.Opus == nil || r.ModelMap.Opus.Effort != "" {
		t.Fatalf("request model map = %+v", r)
	}
	// The window rides along with the effort.
	if r.ModelMap.Haiku.ContextWindow == nil || *r.ModelMap.Haiku.ContextWindow != 200000 {
		t.Errorf("haiku = %+v", r.ModelMap.Haiku)
	}
	for _, want := range []string{"haiku=corp-haiku:200000 (effort off)", "sonnet=corp-sonnet (effort high)"} {
		if !strings.Contains(out, want) {
			t.Errorf("create output missing %q:\n%s", want, out)
		}
	}
}

func TestProviderCreateModelEffortCodexSlot(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderResult: providerFixture("cx")}
	_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "create", "--name", "cx", "--engine", "codex",
		"--base-url", "https://gw.example.com/v1", "--model", "default=gateway-default", "--model-effort", "default=xhigh")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	if r := fc.LastProviderCreate; r == nil || r.ModelMap.Default == nil || r.ModelMap.Default.Effort != "xhigh" {
		t.Errorf("request = %+v", r)
	}
}

func TestProviderModelEffortRefusals(t *testing.T) {
	create := []string{"provider", "create", "--name", "corp", "--base-url", "https://gw.example.com/anthropic", "--model", "haiku=h", "--model", "sonnet=s"}
	cases := []struct {
		name  string
		extra []string
		want  string
	}{
		{"alias absent from the --model set", []string{"--model-effort", "opus=high"}, "no --model opus was given"},
		{"alias that is no model slot", []string{"--model-effort", "turbo=high"}, "no --model turbo was given"},
		{"invalid value", []string{"--model-effort", "haiku=ultra"}, "effort for haiku must be one of low, medium, high, xhigh, max or off"},
		{"wrong case", []string{"--model-effort", "haiku=High"}, "effort for haiku must be one of low, medium, high, xhigh, max or off"},
		{"no equals", []string{"--model-effort", "haiku"}, "invalid --model-effort"},
		{"empty value", []string{"--model-effort", "haiku="}, "invalid --model-effort"},
		{"duplicate", []string{"--model-effort", "haiku=low", "--model-effort", "haiku=high"}, "--model-effort haiku given more than once"},
		{"the same gateway model both off and not", []string{"--model-effort", "haiku=off", "--model-effort", "sonnet=low"}, "use the same gateway model, so both or neither must set effort off"},
	}
	for _, c := range cases {
		t.Run("create "+c.name, func(t *testing.T) {
			fc := &uzicli.FakeClient{ProviderResult: providerFixture("corp")}
			args := append([]string{}, create...)
			if c.name == "the same gateway model both off and not" {
				args = []string{"provider", "create", "--name", "corp", "--base-url", "https://gw.example.com/anthropic", "--model", "haiku=same", "--model", "sonnet=same"}
			}
			_, errOut, code := runCLI(t, fakeEnv(fc), append(args, c.extra...)...)
			if code != uzicli.ExitUsage || !strings.Contains(errOut, c.want) {
				t.Errorf("exit = %d, stderr %q, want usage error containing %q", code, errOut, c.want)
			}
			if fc.LastProviderCreate != nil {
				t.Errorf("a request was sent: %+v", fc.LastProviderCreate)
			}
		})
	}

	t.Run("edit without --model", func(t *testing.T) {
		fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
		for _, args := range [][]string{
			{"provider", "edit", "corp", "--model-effort", "haiku=low"},
			{"provider", "edit", "corp", "--name", "renamed", "--model-effort", "haiku=low"},
		} {
			_, errOut, code := runCLI(t, fakeEnv(fc), args...)
			if code != uzicli.ExitUsage || !strings.Contains(errOut, "--model-effort needs --model") || fc.LastProviderPatch != nil {
				t.Errorf("%v: exit = %d, stderr %q, patch %+v", args, code, errOut, fc.LastProviderPatch)
			}
		}
	})
	t.Run("edit with an alias absent from --model", func(t *testing.T) {
		fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
		_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--model", "haiku=h", "--model-effort", "sonnet=low")
		if code != uzicli.ExitUsage || !strings.Contains(errOut, "no --model sonnet was given") || fc.LastProviderPatch != nil {
			t.Errorf("exit = %d, stderr %q, patch %+v", code, errOut, fc.LastProviderPatch)
		}
	})
	t.Run("edit with an invalid value", func(t *testing.T) {
		fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp"))}
		_, errOut, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--model", "haiku=h", "--model-effort", "haiku=ultra")
		if code != uzicli.ExitUsage || !strings.Contains(errOut, "effort for haiku must be one of low, medium, high, xhigh, max or off") || fc.LastProviderPatch != nil {
			t.Errorf("exit = %d, stderr %q, patch %+v", code, errOut, fc.LastProviderPatch)
		}
	})
}

func TestProviderEditSendsModelEfforts(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(providerFixture("corp")), ProviderResult: effortedProvider("corp")}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp",
		"--model", "haiku=h2", "--model", "sonnet=s2", "--model-effort", "haiku=off", "--model-effort", "sonnet=high")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	p := fc.LastProviderPatch
	if p == nil || p.ModelMap == nil || p.ModelMap.Haiku.Effort != "off" || p.ModelMap.Sonnet == nil || p.ModelMap.Sonnet.Effort != "high" {
		t.Fatalf("patch = %+v", p)
	}
	if !strings.Contains(out, "haiku=corp-haiku:200000 (effort off)") {
		t.Errorf("edit output lacks the effort:\n%s", out)
	}
	// An edit that repeats --model without --model-effort drops the efforts: the map is replaced whole.
	fc = &uzicli.FakeClient{ProviderList: enabledList(effortedProvider("corp")), ProviderResult: providerFixture("corp")}
	if _, _, code := runCLI(t, fakeEnv(fc), "provider", "edit", "corp", "--model", "haiku=h2"); code != uzicli.ExitOK ||
		fc.LastProviderPatch.ModelMap == nil || fc.LastProviderPatch.ModelMap.Haiku.Effort != "" {
		t.Errorf("edit without efforts: code %d patch %+v", code, fc.LastProviderPatch)
	}
}

func TestProviderListShowsAndCarriesModelEfforts(t *testing.T) {
	fc := &uzicli.FakeClient{ProviderList: enabledList(effortedProvider("corp"))}
	out, errOut, code := runCLI(t, fakeEnv(fc), "provider", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, stderr %q", code, errOut)
	}
	if !strings.Contains(out, "haiku=corp-haiku:200000 (effort off) sonnet=corp-sonnet (effort high)") {
		t.Errorf("list output lacks the efforts:\n%s", out)
	}
	out, _, code = runCLI(t, fakeEnv(fc), "--json", "provider", "list")
	var got apitypes.ProviderListDTO
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil || len(got.Providers) != 1 ||
		got.Providers[0].ModelMap.Haiku.Effort != "off" || got.Providers[0].ModelMap.Sonnet == nil || got.Providers[0].ModelMap.Sonnet.Effort != "high" {
		t.Errorf("json list: code %d, out %q", code, out)
	}
	if !strings.Contains(out, `"effort": "off"`) && !strings.Contains(out, `"effort":"off"`) {
		t.Errorf("json list lacks the effort key: %s", out)
	}
}
