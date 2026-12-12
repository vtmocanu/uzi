package uzicli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

const providerEnvelope = `{"provider":{"id":"p/1","name":"corp","engine":"claude","retired":false,"current_revision":2,"protocol":"anthropic_messages","base_url":"https://gw.example.com/a","auth_style":"bearer","model_map":{"haiku":{"model":"h"}},"has_key":false,"key_enabled":false,"probe":null}}`

func TestHTTPClientProviders(t *testing.T) {
	type seen struct{ method, path, body string }
	var got seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = seen{r.Method, r.URL.EscapedPath(), string(b)}
		switch {
		case r.URL.EscapedPath() == "/api/me/providers" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"enabled":true,"providers":[],"allowed_base_urls":["https://gw.example.com/a"]}`))
		case r.URL.EscapedPath() == "/api/me/providers/p%2F1/test":
			_, _ = w.Write([]byte(`{"probe":{"auth_result":"ok","tool_result":"not_supported","probed_at":"2026-01-01T00:00:00Z"},"key_shape_warning":"number_only"}`))
		case r.URL.EscapedPath() == "/api/me/providers/p2/test":
			// A server with no key-shape finding (or one older than the member) omits it.
			_, _ = w.Write([]byte(`{"probe":{"auth_result":"rejected","probed_at":"2026-01-01T00:00:00Z"}}`))
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/me/providers":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(providerEnvelope))
		default:
			_, _ = w.Write([]byte(providerEnvelope))
		}
	}))
	defer srv.Close()
	c := newTestClient(srv)
	ctx := context.Background()

	list, err := c.ListProviders(ctx)
	if err != nil || !list.Enabled || len(list.AllowedBaseURLs) != 1 || got.method != http.MethodGet || got.path != "/api/me/providers" {
		t.Fatalf("list: %+v err=%v seen=%+v", list, err, got)
	}

	created, err := c.CreateProvider(ctx, apitypes.ProviderCreateRequest{Name: "corp", Engine: "claude", Protocol: "anthropic_messages", BaseURL: "https://gw.example.com/a", AuthStyle: "bearer", ModelMap: apitypes.ModelMapDTO{Haiku: apitypes.ModelEntryDTO{Model: "h"}}})
	if err != nil || created.ID != "p/1" || created.CurrentRevision != 2 || got.method != http.MethodPost || got.path != "/api/me/providers" {
		t.Fatalf("create: %+v err=%v seen=%+v", created, err, got)
	}
	if want := `{"name":"corp","engine":"claude","protocol":"anthropic_messages","base_url":"https://gw.example.com/a","auth_style":"bearer","model_map":{"haiku":{"model":"h"}}}`; got.body != want {
		t.Fatalf("create body = %s", got.body)
	}

	name := "new"
	edited, err := c.EditProvider(ctx, "p/1", apitypes.ProviderPatchRequest{Name: &name})
	if err != nil || edited.Name != "corp" || got.method != http.MethodPatch || got.path != "/api/me/providers/p%2F1" || got.body != `{"name":"new"}` {
		t.Fatalf("edit: %+v err=%v seen=%+v", edited, err, got)
	}

	retired, err := c.RetireProvider(ctx, "p/1")
	if err != nil || retired.ID != "p/1" || got.method != http.MethodPost || got.path != "/api/me/providers/p%2F1/retire" {
		t.Fatalf("retire: %+v err=%v seen=%+v", retired, err, got)
	}

	res, err := c.TestProvider(ctx, "p/1", "")
	if err != nil || res.Probe == nil || res.Probe.AuthResult != "ok" || res.Probe.ToolResult != "not_supported" || got.method != http.MethodPost || got.path != "/api/me/providers/p%2F1/test" {
		t.Fatalf("test: %+v err=%v seen=%+v", res, err, got)
	}
	if res.KeyShapeWarning != "number_only" {
		t.Errorf("test key_shape_warning = %q, want %q", res.KeyShapeWarning, "number_only")
	}

	// A response without the member decodes to the empty warning, probe intact.
	res, err = c.TestProvider(ctx, "p2", "")
	if err != nil || res.Probe == nil || res.Probe.AuthResult != "rejected" || got.path != "/api/me/providers/p2/test" {
		t.Fatalf("test without warning: %+v err=%v seen=%+v", res, err, got)
	}
	if res.KeyShapeWarning != "" {
		t.Errorf("test without key_shape_warning = %q, want empty", res.KeyShapeWarning)
	}
}

func TestHTTPClientSetClaudeProviderSource(t *testing.T) {
	var method, path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, body = r.Method, r.URL.EscapedPath(), string(b)
		if strings.Contains(body, "unusable") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"the provider cannot be the Claude source: the provider is retired","reason":"provider_source_unusable"}`))
			return
		}
		if strings.Contains(body, "null") {
			_, _ = w.Write([]byte(`{"claude_provider_id":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"claude_provider_id":"p-1"}`))
	}))
	defer srv.Close()
	c := newTestClient(srv)
	ctx := context.Background()

	id := "p-1"
	got, err := c.SetClaudeProviderSource(ctx, &id)
	if err != nil || got == nil || *got != "p-1" || method != http.MethodPut || path != "/api/me/providers/claude-source" || body != `{"provider_id":"p-1"}` {
		t.Fatalf("select: %v err=%v %s %s %s", got, err, method, path, body)
	}
	got, err = c.SetClaudeProviderSource(ctx, nil)
	if err != nil || got != nil || body != `{"provider_id":null}` {
		t.Fatalf("clear: %v err=%v body=%s", got, err, body)
	}
	bad := "unusable"
	_, err = c.SetClaudeProviderSource(ctx, &bad)
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != ExitConflict || ee.Reason != "provider_source_unusable" {
		t.Fatalf("refusal = %#v, want a conflict carrying the reason", err)
	}
}

func TestHTTPClientSetCodexProviderSource(t *testing.T) {
	var method, path, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, body = r.Method, r.URL.EscapedPath(), string(b)
		if strings.Contains(body, "unusable") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"the provider cannot be the Codex source: the provider is retired","reason":"provider_source_unusable"}`))
			return
		}
		if strings.Contains(body, "null") {
			_, _ = w.Write([]byte(`{"codex_provider_id":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"codex_provider_id":"p-1"}`))
	}))
	defer srv.Close()
	c := newTestClient(srv)
	ctx := context.Background()

	id := "p-1"
	got, err := c.SetCodexProviderSource(ctx, &id)
	if err != nil || got == nil || *got != "p-1" || method != http.MethodPut || path != "/api/me/providers/codex-source" || body != `{"provider_id":"p-1"}` {
		t.Fatalf("select: %v err=%v %s %s %s", got, err, method, path, body)
	}
	got, err = c.SetCodexProviderSource(ctx, nil)
	if err != nil || got != nil || body != `{"provider_id":null}` {
		t.Fatalf("clear: %v err=%v body=%s", got, err, body)
	}
	bad := "unusable"
	_, err = c.SetCodexProviderSource(ctx, &bad)
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != ExitConflict || ee.Reason != "provider_source_unusable" {
		t.Fatalf("refusal = %#v, want a conflict carrying the reason", err)
	}
}

// The level is sent as {"effort":"<level>"} and nothing is sent without one; the effort_check
// member of the reply is decoded as the server sent it.
func TestHTTPClientTestProviderEffortBody(t *testing.T) {
	var body, contentType string
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body, contentType = string(b), r.Header.Get("Content-Type")
		calls++
		_, _ = w.Write([]byte(`{"probe":{"auth_result":"ok","tool_result":"passed","probed_at":"2026-01-01T00:00:00Z"},"effort_check":{"outcome":"accepted","level":"high","model":"m1","source":"requested"}}`))
	}))
	defer srv.Close()
	c := newTestClient(srv)

	res, err := c.TestProvider(context.Background(), "p1", "high")
	if err != nil {
		t.Fatal(err)
	}
	if body != `{"effort":"high"}` || contentType != "application/json" || calls != 1 {
		t.Errorf("with a level: body %q content-type %q calls %d", body, contentType, calls)
	}
	want := &apitypes.ProviderEffortCheckDTO{Outcome: "accepted", Level: "high", Model: "m1", Source: "requested"}
	if res.EffortCheck == nil || *res.EffortCheck != *want {
		t.Errorf("effort_check = %+v, want %+v", res.EffortCheck, want)
	}

	if _, err := c.TestProvider(context.Background(), "p1", ""); err != nil {
		t.Fatal(err)
	}
	if body != "" || contentType != "" || calls != 2 {
		t.Errorf("without a level: body %q content-type %q calls %d, want no body", body, contentType, calls)
	}
}

// TestProvider runs on its own, longer deadline: a gateway slower than the shared client's Timeout
// still succeeds, and the shared client's Timeout is left as it was.
func TestHTTPClientTestProviderUsesOwnTimeout(t *testing.T) {
	prev := providerTestTimeout
	providerTestTimeout = 2 * time.Second
	t.Cleanup(func() { providerTestTimeout = prev })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"probe":{"auth_result":"ok","probed_at":"2026-01-01T00:00:00Z"}}`))
	}))
	defer srv.Close()
	c := newTestClient(srv)
	hc := *c.HTTP
	hc.Timeout = 50 * time.Millisecond
	c.HTTP = &hc

	res, err := c.TestProvider(context.Background(), "p1", "")
	if err != nil || res.Probe == nil || res.Probe.AuthResult != "ok" {
		t.Fatalf("slow test call: %+v err=%v", res, err)
	}
	if c.HTTP.Timeout != 50*time.Millisecond {
		t.Errorf("shared client Timeout = %v, want it unchanged at 50ms", c.HTTP.Timeout)
	}
	// The shared client still enforces its own bound for every other call.
	if _, err := c.ListProviders(context.Background()); err == nil {
		t.Error("ListProviders on the 50ms shared client should time out against the 200ms server")
	}
}

// The Test path keeps the shipped CheckRedirect: a redirect is refused and the bearer is never
// replayed to the target.
func TestHTTPClientTestProviderRefusesRedirect(t *testing.T) {
	var targetHits atomic.Int32
	var targetSawAuth atomic.Bool
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			targetSawAuth.Store(true)
		}
		_, _ = w.Write([]byte(`{"probe":{"auth_result":"ok"}}`))
	}))
	defer plain.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/api/me/providers/p1/test", http.StatusTemporaryRedirect)
	}))
	defer tlsSrv.Close()

	c := NewHTTPClient(Settings{URL: tlsSrv.URL, Token: "uzc_secret"})
	c.HTTP.Transport = tlsSrv.Client().Transport
	before := c.HTTP.Timeout

	_, err := c.TestProvider(context.Background(), "p1", "high")
	if err == nil {
		t.Fatal("want an error when the API redirects, got nil")
	}
	if ExitCodeFor(err) != ExitUnreachable {
		t.Errorf("redirect refusal exit = %d, want %d", ExitCodeFor(err), ExitUnreachable)
	}
	if targetHits.Load() != 0 || targetSawAuth.Load() {
		t.Fatalf("redirect target contacted %d times, saw bearer: %v", targetHits.Load(), targetSawAuth.Load())
	}
	if c.HTTP.Timeout != before {
		t.Errorf("shared client Timeout changed: %v -> %v", before, c.HTTP.Timeout)
	}
}

// The https and destination guards of newRequest still run before a credential is attached.
func TestHTTPClientTestProviderKeepsRequestGuards(t *testing.T) {
	c := NewHTTPClient(Settings{URL: "http://gw.example.com", Token: "uzc_secret"})
	_, err := c.TestProvider(context.Background(), "p1", "")
	if err == nil || ExitCodeFor(err) != ExitUsage {
		t.Fatalf("plaintext non-loopback URL: err = %v (exit %d), want a usage refusal", err, ExitCodeFor(err))
	}
}
