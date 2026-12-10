package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

const selectionProviderID = "f1f3a819-4bc8-4a05-81b7-6d3dbed24d0d"

func providerHTTPEnv(t *testing.T, handler http.HandlerFunc) Env {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return fakeEnv(uzicli.NewHTTPClient(uzicli.Settings{URL: srv.URL, Token: "test"}))
}

func providerWireFields(t *testing.T, r *http.Request) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
		t.Errorf("decode %s %s: %v", r.Method, r.URL, err)
	}
	return fields
}

func TestProviderCreateWire(t *testing.T) {
	for _, cmd := range []struct {
		name, path, response string
		args                 []string
	}{
		{"run", "/api/repos/repo1/runs", `{"run":{"id":"r1","status":"queued"}}`,
			[]string{"run", "create", "--repo", "repo1", "--issue", "42"}},
		{"schedule", "/api/repos/repo1/schedules", `{"id":"s1"}`,
			[]string{"schedule", "create", "--repo", "repo1", "--issue", "42", "--cron", "0 9 * * *"}},
	} {
		for _, tc := range []struct {
			name, want string
			flags      []string
		}{
			{name: "omitted"},
			{name: "none", want: `"none"`, flags: []string{"--provider", "none"}},
			{name: "raw name", want: `" Team Gateway "`, flags: []string{"--provider", " Team Gateway "}},
			{name: "UUID", want: `"` + selectionProviderID + `"`, flags: []string{"--provider", selectionProviderID}},
		} {
			t.Run(cmd.name+"/"+tc.name, func(t *testing.T) {
				var posts atomic.Int32
				env := providerHTTPEnv(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.RequestURI() != cmd.path {
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						http.NotFound(w, r)
						return
					}
					posts.Add(1)
					if got := string(providerWireFields(t, r)["provider"]); got != tc.want {
						t.Errorf("provider JSON = %q, want %q (empty means omitted)", got, tc.want)
					}
					_, _ = io.WriteString(w, cmd.response)
				})
				_, stderr, code := runCLI(t, env, append(append([]string{}, cmd.args...), tc.flags...)...)
				if code != 0 || posts.Load() != 1 {
					t.Fatalf("exit = %d, posts = %d, stderr = %q", code, posts.Load(), stderr)
				}
			})
		}
	}
}

func TestProviderCreateRejectsBlankBeforeAnyRequest(t *testing.T) {
	withVersion(t, "v1.2.3")
	t.Setenv("UZI_VERSION_CHECK", "1")
	t.Setenv("UZI_CONTEXT", "")

	for _, cmd := range []struct {
		name string
		args []string
	}{
		{"run", []string{"run", "create", "--repo", "repo1", "--issue", "42"}},
		{"schedule", []string{"schedule", "create", "--repo", "repo1", "--issue", "42", "--cron", "0 9 * * *"}},
	} {
		for _, tc := range []struct {
			name, value string
		}{
			{"empty", ""},
			{"whitespace", " \t\u00a0"},
		} {
			t.Run(cmd.name+"/"+tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}))
				t.Cleanup(srv.Close)
				// A cold version cache and a named token would each trigger a GET.
				env := skewEnv(t, uzicli.NewHTTPClient(uzicli.Settings{URL: srv.URL, Token: "test"}))
				args := append(append([]string{}, cmd.args...), "--url", srv.URL, "--token", "team-token", "--provider", tc.value)
				out, stderr, code := runCLI(t, env, args...)
				const want = "uzi: --provider must be a non-blank provider name or UUID, or 'none'\n"
				if code != uzicli.ExitUsage || out != "" || stderr != want {
					t.Errorf("exit = %d, stdout = %q, stderr = %q; want exit %d, empty stdout, and stderr %q",
						code, out, stderr, uzicli.ExitUsage, want)
				}
			})
		}
	}
}

func TestRunCreateProviderRetainedOnRetry(t *testing.T) {
	var posts atomic.Int32
	env := providerHTTPEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/api/repos/repo1/runs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		if got := string(providerWireFields(t, r)["provider"]); got != `"Team Gateway"` {
			t.Errorf("provider JSON = %q on create attempt", got)
		}
		if posts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"registration busy; retry"}`)
			return
		}
		_, _ = io.WriteString(w, `{"run":{"id":"r1","status":"queued"}}`)
	})
	args := []string{"run", "create", "--repo", "repo1", "--issue", "42", "--provider", "Team Gateway"}
	// Re-issuing the same command after a retryable failure keeps the explicit selection.
	// Each invocation sends one POST, since the transport does not replay mutations.
	_, stderr, code := runCLI(t, env, args...)
	if code != uzicli.ExitUnreachable || posts.Load() != 1 {
		t.Fatalf("first attempt exit = %d, posts = %d, stderr = %q", code, posts.Load(), stderr)
	}
	_, stderr, code = runCLI(t, env, args...)
	if code != 0 || posts.Load() != 2 {
		t.Fatalf("retry exit = %d, posts = %d, stderr = %q", code, posts.Load(), stderr)
	}
}

func TestScheduleEditProviderWire(t *testing.T) {
	for _, origin := range []string{"user", "default"} {
		for _, tc := range []struct {
			name, wantProvider string
			flags              []string
			sparse             bool
		}{
			{name: "omitted on retime", flags: []string{"--cron", "0 10 * * *"}},
			{name: "combined", wantProvider: `"none"`, flags: []string{"--provider", "none", "--cron", "0 10 * * *"}},
			{name: "none", wantProvider: `"none"`, flags: []string{"--provider", "none"}, sparse: true},
			{name: "clear", wantProvider: "null", flags: []string{"--provider", ""}, sparse: true},
			{name: "raw name", wantProvider: `" Team Gateway "`, flags: []string{"--provider", " Team Gateway "}, sparse: true},
		} {
			t.Run(origin+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var patches atomic.Int32
				model := "old-model"
				env := providerHTTPEnv(t, func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					if r.URL.RequestURI() != "/api/schedules/s1" {
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						http.NotFound(w, r)
						return
					}
					switch r.Method {
					case http.MethodGet:
						_, _ = fmt.Fprintf(w, `{"id":"s1","origin":%q,"target":"sweep","timing":"recurring","cron_expr":"0 9 * * *","timezone":"UTC","model":%q,"provider":%q}`, origin, model, selectionProviderID)
						// Another edit lands after this GET's snapshot, before the next PATCH.
						model = "concurrent-model"
					case http.MethodPatch:
						patches.Add(1)
						fields := providerWireFields(t, r)
						if got := string(fields["provider"]); got != tc.wantProvider {
							t.Errorf("provider JSON = %q, want %q (empty means omitted)", got, tc.wantProvider)
						}
						if tc.sparse && len(fields) != 1 {
							t.Errorf("provider-only PATCH contains %d fields, want one (model = %s)", len(fields), fields["model"])
						}
						if !tc.sparse && string(fields["cron_expr"]) != `"0 10 * * *"` {
							t.Errorf("cron_expr = %s, want new cron", fields["cron_expr"])
						}
						if raw, present := fields["model"]; present {
							if err := json.Unmarshal(raw, &model); err != nil {
								t.Errorf("invalid model: %v", err)
							}
						}
						_, _ = fmt.Fprintf(w, `{"id":"s1","model":%q}`, model)
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL)
						http.NotFound(w, r)
					}
				})
				out, stderr, code := runCLI(t, env, append([]string{"schedule", "edit", "s1", "--json"}, tc.flags...)...)
				if code != 0 || patches.Load() != 1 {
					t.Fatalf("exit = %d, patches = %d, stderr = %q", code, patches.Load(), stderr)
				}
				if tc.sparse {
					var reply struct {
						Model string
					}
					if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.Model != "concurrent-model" {
						t.Fatalf("PATCH result model = %q, want concurrent-model (decode error %v)", reply.Model, err)
					}
				}
			})
		}
	}
}

func TestScheduleProviderEditPrintsOneLine(t *testing.T) {
	env := providerHTTPEnv(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"id":"s1","origin":"user","target":"sweep","timing":"recurring"}`)
		case http.MethodPatch:
			_, _ = fmt.Fprintf(w, `{"id":"s1","timing":"recurring","cron_expr":"0\n4 * * *","provider":%q,"provider_name":"Team\nGateway"}`, selectionProviderID)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	out, stderr, code := runCLI(t, env, "schedule", "edit", "s1", "--provider", selectionProviderID)
	if code != 0 || !strings.Contains(out, "Team Gateway") || !strings.Contains(out, "0 4 * * *") || strings.Count(out, "\n") != 1 {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, stderr)
	}
}

func TestProviderCLIPropagatesTypedErrors(t *testing.T) {
	for _, tc := range []struct {
		name, reason, message string
		httpStatus, exit      int
		args                  []string
	}{
		{"run", "provider_ambiguous", "multiple visible providers have that name; use the provider UUID",
			http.StatusConflict, uzicli.ExitConflict, []string{"run", "create", "--repo", "repo1", "--issue", "42", "--provider", "Team"}},
		{"schedule create", "provider_schedule_target_unsupported", "provider is only valid for issue and sweep schedules",
			http.StatusBadRequest, uzicli.ExitUsage, []string{"schedule", "create", "--repo", "repo1", "--prompt", "test", "--cron", "0 9 * * *", "--provider", "none"}},
		{"schedule edit", "provider_not_found", "provider not found",
			http.StatusNotFound, uzicli.ExitNotFound, []string{"schedule", "edit", "s1", "--provider", "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := providerHTTPEnv(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.RequestURI() == "/api/schedules/s1" {
					_, _ = io.WriteString(w, `{"id":"s1","origin":"user","target":"sweep"}`)
					return
				}
				w.WriteHeader(tc.httpStatus)
				_, _ = fmt.Fprintf(w, `{"reason":%q,"error":%q}`, tc.reason, tc.message)
			})
			root := newRootCmd(env)
			root.SetArgs(tc.args)
			err := root.ExecuteContext(t.Context())
			var typed *uzicli.ExitError
			if !errors.As(err, &typed) || typed.Code != tc.exit || typed.Reason != tc.reason || typed.Error() != tc.message {
				t.Fatalf("error = %#v, want exit %d, reason %q, message %q", err, tc.exit, tc.reason, tc.message)
			}
		})
	}
}

func TestProviderGetWire(t *testing.T) {
	const providerName = "Team Gateway"
	env := providerHTTPEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		switch r.URL.RequestURI() {
		case "/api/runs/r1":
			_, _ = fmt.Fprintf(w, `{"run":{"id":"r1","status":"queued","provider_id":%q,"provider_name":%q,"provider_choice":"named"}}`, selectionProviderID, providerName)
		case "/api/runs/vendor":
			_, _ = io.WriteString(w, `{"run":{"id":"vendor","status":"queued","provider_id":null,"provider_name":null,"provider_choice":"none"}}`)
		case "/api/schedules/pinned":
			_, _ = fmt.Fprintf(w, `{"id":"pinned","provider":%q,"provider_name":%q}`, selectionProviderID, providerName)
		case "/api/schedules/vendor":
			_, _ = io.WriteString(w, `{"id":"vendor","provider":"none"}`)
		case "/api/schedules/inherit":
			_, _ = io.WriteString(w, `{"id":"inherit"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})

	for _, tc := range []struct {
		id, name string
		args     []string
		want     map[string]string
	}{
		{id: "r1", name: "named run", args: []string{"run", "get"}, want: map[string]string{
			"provider_id":     `"` + selectionProviderID + `"`,
			"provider_name":   `"` + providerName + `"`,
			"provider_choice": `"named"`,
		}},
		{id: "vendor", name: "vendor run", args: []string{"run", "get"}, want: map[string]string{
			"provider_id": "null", "provider_name": "null", "provider_choice": `"none"`,
		}},
		{id: "pinned", name: "named schedule", args: []string{"schedule", "get"}, want: map[string]string{
			"provider": `"` + selectionProviderID + `"`, "provider_name": `"` + providerName + `"`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, code := runCLI(t, env, append(tc.args, tc.id, "--json")...)
			if code != 0 {
				t.Fatalf("get exit = %d, stderr = %q", code, stderr)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(out), &fields); err != nil {
				t.Fatal(err)
			}
			for key, want := range tc.want {
				if got := string(fields[key]); got != want {
					t.Errorf("%s = %s, want %s", key, got, want)
				}
			}
		})
	}
	for _, tc := range []struct {
		id, want string
	}{
		{"pinned", providerName + " (" + selectionProviderID + ", pinned)"},
		{"vendor", "none (vendor only)"},
		{"inherit", "inherit (account selection)"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			out, stderr, code := runCLI(t, env, "schedule", "get", tc.id)
			if code != 0 || !strings.Contains(out, "PROVIDER") || !strings.Contains(out, tc.want) {
				t.Fatalf("schedule get exit = %d, stderr = %q, provider want %q, stdout:\n%s", code, stderr, tc.want, out)
			}
		})
	}
}
