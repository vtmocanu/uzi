package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

const (
	evalTestID    = "11111111-1111-4111-8111-111111111111"
	evalTestTrial = "22222222-2222-4222-8222-222222222222"
	evalTestRepo  = "33333333-3333-4333-8333-333333333333"
)

func runEvalTest(t *testing.T, handler http.HandlerFunc, tty bool, args ...string) (int, string, string) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	env := httpEnv(server)
	var stdout, stderr bytes.Buffer
	env.Stdout, env.Stderr, env.StdoutTTY = &stdout, &stderr, tty
	code := Main(env, append([]string{"eval"}, args...))
	return code, stdout.String(), stderr.String()
}

func TestEvalCreate(t *testing.T) {
	for _, key := range []string{"", "retry-key", "old-two-candidate-key"} {
		t.Run("key="+key, func(t *testing.T) {
			args := []string{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:provider:model",
				"--base", strings.Repeat("a", 40), "--spend-threshold", "0"}
			trials := 1
			if key == "retry-key" {
				args = append(args, "--idempotency-key", key, "--effort", "high", "--provider-id", evalTestTrial)
			} else {
				trials = 3
				args = append(args, "--candidate", "b=claude:model", "--trials", "3",
					"--effort", "a=high", "--provider-id", "a="+evalTestTrial, "--effort", "b=low")
				if key == "" {
					args = append(args, "--lead-reviewer", "claude:opus", "--lead-reviewer-effort", "high")
				} else {
					args = append(args, "--idempotency-key", key)
				}
			}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/evals" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "Bearer uzc_test" {
					t.Errorf("unexpected create request: %s %s", r.Method, r.URL.Path)
				}
				var got map[string]any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode create payload: %v", err)
				}
				if key == "" {
					if value, _ := got["idempotency_key"].(string); uuid.Validate(value) != nil {
						t.Errorf("expected generated UUID, got %q", value)
					}
				} else if got["idempotency_key"] != key {
					t.Errorf("expected supplied key, got %v", got["idempotency_key"])
				}
				delete(got, "idempotency_key")
				want := map[string]any{
					"repo_id": evalTestRepo, "issue_iid": float64(42), "base_sha": strings.Repeat("a", 40), "spend_threshold_usd": float64(0),
					"candidates": []any{map[string]any{
						"label": "a", "harness": "codex", "model": "provider:model", "effort": "high", "provider_id": evalTestTrial, "trials": float64(trials),
					}},
				}
				if key == "" {
					want["lead_reviewer"] = map[string]any{"harness": "claude", "model": "opus", "effort": "high"}
				}
				if key != "retry-key" {
					want["candidates"] = append(want["candidates"].([]any), map[string]any{
						"label": "b", "harness": "claude", "model": "model", "effort": "low", "trials": float64(3),
					})
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("create payload = %#v, want %#v", got, want)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"`+evalTestID+`","status":"draft","revision":1,"admission_summary":{"issue_digest":"frozen","max_trials":1,"capacity_notice":"ordinary slots","estimated_spend_usd":null}}`)
			}, false, args...)
			for _, part := range []string{evalTestID, "draft", "Revision", "frozen", "ordinary slots", "no estimate"} {
				if code != uzicli.ExitOK || !strings.Contains(out, part) {
					t.Fatalf("code=%d, expected %q in %q, stderr=%q", code, part, out, stderr)
				}
			}
		})
	}
}

func TestEvalCreateModelDefaultRequired(t *testing.T) {
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/evals" {
			t.Errorf("unexpected create request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"candidate \"b\" needs an explicit model or a saved default","reason":"model_default_required"}`)
	}, false, "create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=claude:sonnet", "--candidate", "b=claude:inherit",
		"--lead-reviewer", "claude:opus")
	if code != uzicli.ExitUsage || out != "" || !strings.Contains(stderr, `candidate "b"`) ||
		!strings.Contains(stderr, "model_default_required") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestEvalCreateLegacyEmptyOverrides(t *testing.T) {
	req := evalCreateRequest{RepoID: evalTestRepo, IssueIID: 42, IdempotencyKey: "retry-key"}
	err := req.prepare([]string{"a=codex:model"}, []string{""}, []string{""}, 1, false, 0)
	if err != nil || len(req.Candidates) != 1 || req.Candidates[0].Effort != "" || req.Candidates[0].ProviderID != "" {
		t.Fatalf("legacy replay prepare: %+v, %v", req.Candidates, err)
	}
}

func TestEvalConfirmStaleRevision(t *testing.T) {
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"revision":7,"admission_summary":{"grading":{"endpoint":"https://lead.example.test","max_runs":2}}}`)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/api/evals/"+evalTestID+"/confirm" || string(body) != `{"revision":7,"confirm_grading":true}` {
			t.Errorf("confirm request: %s %s %q (%v)", r.Method, r.URL.Path, body, err)
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"stale revision","reason":"revision_mismatch"}`)
	}, false, "confirm", evalTestID, "--revision", "7", "--confirm-grading")
	if code != uzicli.ExitConflict || out != "" || !strings.Contains(stderr, "revision_mismatch") {
		t.Fatalf("code=%d, stdout=%q, stderr=%q", code, out, stderr)
	}
}

func TestEvalConfirmPreviewsBothReviewerDestinations(t *testing.T) {
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"revision":7,"admission_summary":{"grading":{"endpoint":"https://lead.example.test","cross_endpoint":"https://cross.example.test","max_runs":8}}}`)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != `{"revision":7,"confirm_grading":true,"confirm_cross_grading":true}` {
			t.Errorf("confirmation = %q (%v)", body, err)
		}
		_, _ = io.WriteString(w, `{}`)
	}, false, "confirm", evalTestID, "--revision", "7", "--confirm-grading")
	if code != 0 || !strings.Contains(stderr, "up to 8 grading runs") ||
		!strings.Contains(stderr, "https://lead.example.test (lead) and https://cross.example.test (cross)") {
		t.Fatalf("confirm code=%d, preview=%q", code, stderr)
	}
}

func TestEvalConfirmPreviewsThePairwiseMaximumBeforeConsent(t *testing.T) {
	for _, accept := range []bool{false, true} {
		t.Run(fmt.Sprint(accept), func(t *testing.T) {
			args := []string{"confirm", evalTestID, "--revision", "7", "--confirm-grading"}
			if accept {
				args = append(args, "--confirm-pairwise-grading")
			}
			posted := false
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"revision":7,"admission_summary":{"grading":{"endpoint":"https://lead.example.test","max_runs":6,"max_pairwise_runs":6}}}`)
					return
				}
				posted = true
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != `{"revision":7,"confirm_grading":true,"confirm_pairwise_grading":true}` {
					t.Errorf("pairwise confirmation = %q (%v)", body, err)
				}
				_, _ = io.WriteString(w, `{}`)
			}, false, args...)
			if posted != accept || (code == uzicli.ExitOK) != accept ||
				!strings.Contains(stderr, "up to 6 pairwise grading runs sending both paired diffs to https://lead.example.test") {
				t.Fatalf("posted=%v code=%d preview=%q", posted, code, stderr)
			}
		})
	}
}

func TestEvalGetFormats(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		json    bool
		visible string
	}{
		{"human", `{"id":"` + evalTestID + `","status":"draft\u001b[31m\nspoof","revision":1,"admission_summary":{"notice":"hello` + "\u009b\u202e" + ` world"},"trial_id":"` + evalTestTrial + `"}`, false, evalTestTrial},
		{"fallback", `{"unexpected":"hello` + "\u009b\u202e" + ` world","number":9007199254740993}`, false, "9007199254740993"},
		{"json", `{"unexpected":"hello` + "\u009b\u202e" + ` world","number":9007199254740993}`, true, "9007199254740993"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"get", evalTestID}
			if tc.json {
				args = append(args, "--json")
			}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/evals/"+evalTestID {
					t.Errorf("get request: %s %s", r.Method, r.URL.Path)
				}
				_, _ = io.WriteString(w, tc.body)
			}, false, args...)
			if code != uzicli.ExitOK || stderr != "" || !strings.Contains(out, tc.visible) {
				t.Fatalf("code=%d, stdout=%q, stderr=%q", code, out, stderr)
			}
			if tc.json {
				if !json.Valid([]byte(out)) || !strings.Contains(out, "\u009b\u202e") {
					t.Fatalf("JSON changed server fields: %q", out)
				}
			} else if strings.ContainsAny(out, "\x1b\u009b\u202e") || strings.Contains(out, "\nspoof") {
				t.Fatalf("unsafe human output: %q", out)
			}
		})
	}
}

func TestEvalPatchDownload(t *testing.T) {
	patch := []byte("diff --git a/x b/x\r\n+\x1b\x00\xff")
	for _, tc := range []struct {
		name   string
		status int
		body   []byte
		tty    bool
		json   bool
		code   int
	}{
		{name: "raw", status: http.StatusOK, body: patch},
		{name: "json", status: http.StatusOK, body: patch, tty: true, json: true},
		{name: "tty", tty: true, code: uzicli.ExitUsage},
		{name: "missing", status: http.StatusNotFound, body: []byte(`{"error":"no patch"}`), code: uzicli.ExitNotFound},
		{name: "partial", status: http.StatusPartialContent, body: patch, code: uzicli.ExitGeneric},
		{name: "oversize", status: http.StatusOK, body: bytes.Repeat([]byte("x"), (2<<20)+1), code: uzicli.ExitGeneric},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"patch", evalTestID, evalTestTrial}
			if tc.json {
				args = append(args, "--json")
			}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 {
					t.Error("refused patch sent a request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != "/api/evals/"+evalTestID+"/trials/"+evalTestTrial+"/patch" {
					t.Errorf("patch request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			}, tc.tty, args...)
			if code != tc.code {
				t.Fatalf("code=%d, want %d, stderr=%q", code, tc.code, stderr)
			}
			switch {
			case tc.code != uzicli.ExitOK && out != "":
				t.Fatalf("failed patch wrote %d bytes", len(out))
			case tc.json:
				var download struct {
					Patch []byte `json:"patch_base64"`
				}
				if err := json.Unmarshal([]byte(out), &download); err != nil || !bytes.Equal(download.Patch, patch) {
					t.Fatalf("patch JSON = %q (%v)", out, err)
				}
			case tc.code == uzicli.ExitOK && out != string(patch):
				t.Fatalf("patch bytes = %q, want %q", out, patch)
			}
		})
	}
}

func TestEvalRejectsInvalidArgumentsBeforeRequest(t *testing.T) {
	for _, args := range [][]string{
		{"confirm", evalTestID},
		{"get", "../me"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--candidate", "b=claude:model"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--idempotency-key", "retry", "--lead-reviewer", ""},
		{"patch", evalTestID, "not-a-trial-id"},
		{"create", "--repo", evalTestRepo, "--issue", "0", "--candidate", "a=codex:model"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--trials", "2"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--candidate", "a=claude:model"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--candidate", "b=claude:model", "--effort", "c=high"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--candidate", "b=claude:model", "--trials", "0"},
		{"create", "--repo", evalTestRepo, "--issue", "42", "--candidate", "a=codex:model", "--candidate", "b=claude:model", "--trials", "4"},
	} {
		code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, _ *http.Request) {
			t.Errorf("invalid args sent a request: %v", args)
			w.WriteHeader(http.StatusBadRequest)
		}, false, args...)
		if code != uzicli.ExitUsage || out != "" || stderr == "" {
			t.Fatalf("%v: code=%d, stdout=%q, stderr=%q", args, code, out, stderr)
		}
	}
}

func TestEvalControlAndReportCommands(t *testing.T) {
	for _, tc := range []struct {
		cmd, method, suffix, reply, want string
	}{
		{"list", http.MethodGet, "", `{"evals":[{"id":"example","status":"completed"}],"next_cursor":"next"}`, "Next cursor"},
		{"report", http.MethodGet, "/report", `{"id":"x","status":"failed","revision":1,"failure_reason":"configuration_invalidated","candidate_counts":[{"label":"a","passes":1}],"cost_notice":"cost unknown"}`, "configuration_invalidated"},
		{"cancel", http.MethodPost, "/cancel", `{"id":"x","status":"cancelled","revision":1}`, "cancelled"},
		{"delete", http.MethodDelete, "", "", ""},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			args := []string{tc.cmd}
			path := "/api/evals"
			if tc.cmd != "list" {
				args = append(args, evalTestID)
				path += "/" + evalTestID + tc.suffix
			}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.Path != path {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if tc.reply == "" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				_, _ = io.WriteString(w, tc.reply)
			}, false, args...)
			if code != uzicli.ExitOK || !strings.Contains(out, tc.want) {
				t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

type evalPreviewErrorWriter struct {
	n      int
	failAt int
	err    error
}

func (w *evalPreviewErrorWriter) Write(p []byte) (int, error) {
	w.n++
	if w.n == w.failAt {
		return 0, w.err
	}
	return len(p), nil
}

func TestEvalConfirmCannotProceedWhenConsentPreviewCannotBeWritten(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/evals/"+evalTestID {
					t.Errorf("unexpected request after preview failure: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = io.WriteString(w, `{"revision":7,"admission_summary":{"grading":{"endpoint":"https://example.test","max_runs":3,"admission_notice":"Reviewer work can wait."}}}`)
			}))
			t.Cleanup(server.Close)
			env := httpEnv(server)
			writeErr := errors.New("could not write preview")
			answers := strings.NewReader("yes\n")
			env.Stdin, env.StdinTTY = answers, true
			env.Stderr = &evalPreviewErrorWriter{failAt: failAt, err: writeErr}
			cmd := newEvalConfirmCmd(env, &globalFlags{})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{evalTestID, "--revision", "7"})
			if err := cmd.Execute(); !errors.Is(err, writeErr) {
				t.Fatalf("confirm error = %v, want %v", err, writeErr)
			}
			if answers.Len() != len("yes\n") {
				t.Fatal("consent was read despite the failed preview")
			}
		})
	}
}

func TestEvalCreateCrossReviewerProviders(t *testing.T) {
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me/providers":
			_, _ = io.WriteString(w, `{"enabled":true,"providers":[{"id":"`+evalTestID+`","name":"lead gateway","engine":"claude"}]}`)
		case "/api/evals":
			var req evalCreateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode reviewer request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lead := &evalReviewerRequest{Harness: "claude", Model: "sonnet", ProviderID: evalTestID}
			cross := &evalReviewerRequest{Model: "gpt-6-sol", Effort: "medium", ProviderID: evalTestTrial}
			if !reflect.DeepEqual(req.LeadReviewer, lead) || !reflect.DeepEqual(req.CrossReviewer, cross) {
				t.Errorf("reviewers = %+v and %+v", req.LeadReviewer, req.CrossReviewer)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}, false, "create", "--repo", evalTestRepo, "--issue", "7",
		"--candidate", "a=claude:sonnet", "--candidate", "b=codex:gpt-6-sol",
		"--lead-reviewer", "claude:sonnet", "--lead-reviewer-provider", "lead gateway",
		"--cross-reviewer", "gpt-6-sol", "--cross-reviewer-provider", evalTestTrial, "--cross-reviewer-effort", "medium")
	if code != uzicli.ExitOK {
		t.Fatalf("create exit=%d, stderr=%q", code, stderr)
	}
}

// TestEvalCreateOrganizationFundedProviders is the CLI compatibility smoke for organization-funded Claude
// providers in evals (issue #4900). The CLI gained no flag for them: an organization-funded definition
// is one more entry in the visible provider list, so a reviewer names it by name or id, and a candidate
// passes its id through --provider-id. The server derives the key mode and holds the key; the request
// carries ids and nothing else about the definition.
func TestEvalCreateOrganizationFundedProviders(t *testing.T) {
	const (
		orgID      = "44444444-4444-4444-8444-444444444444"
		sharedID   = "55555555-5555-4555-8555-555555555555"
		orgName    = "Org Claude"
		codexOrgID = "66666666-6666-4666-8666-666666666666"
		orgURL     = "https://gateway.org-claude.example.test"
	)
	listing := `{"enabled":true,"allowed_base_urls":[],"providers":[` +
		`{"id":"` + sharedID + `","name":"Team Claude","engine":"claude","credential_mode":"per_user_key","base_url":"https://gateway.team-claude.example.test","has_key":true,"key_enabled":true},` +
		`{"id":"` + orgID + `","name":"` + orgName + `","engine":"claude","credential_mode":"operator_key","base_url":"` + orgURL + `","has_key":true,"key_enabled":true,"probe":null}]}`
	candidates := func(aProvider string) []any {
		a := map[string]any{"label": "a", "harness": "claude", "model": "sonnet", "trials": float64(1)}
		if aProvider != "" {
			a["provider_id"] = aProvider
		}
		return []any{a, map[string]any{"label": "b", "harness": "codex", "model": "gpt-6-sol", "trials": float64(1)}}
	}
	codexCandidates := func() []any {
		out := candidates("")
		out[1].(map[string]any)["provider_id"] = codexOrgID
		return out
	}
	base := []string{"create", "--repo", evalTestRepo, "--issue", "7", "--candidate", "a=claude:sonnet", "--candidate", "b=codex:gpt-6-sol"}
	for _, tc := range []struct {
		name      string
		args      []string
		want      map[string]any
		listCalls int32
	}{
		{
			name: "lead reviewer by name and candidate by id",
			args: []string{"--lead-reviewer", "claude:sonnet", "--lead-reviewer-provider", orgName, "--provider-id", "a=" + orgID},
			want: map[string]any{
				"candidates":    candidates(orgID),
				"lead_reviewer": map[string]any{"harness": "claude", "model": "sonnet", "provider": orgID},
			},
			listCalls: 1,
		},
		{
			// The cross reviewer is on the opposite harness, so a Claude cross reviewer pairs with a Codex lead.
			name: "cross reviewer by name, matched case-insensitively",
			args: []string{"--lead-reviewer", "codex:gpt-6-sol", "--cross-reviewer", "sonnet", "--cross-reviewer-provider", "org claude"},
			want: map[string]any{
				"candidates":     candidates(""),
				"lead_reviewer":  map[string]any{"harness": "codex", "model": "gpt-6-sol"},
				"cross_reviewer": map[string]any{"model": "sonnet", "provider": orgID},
			},
			listCalls: 1,
		},
		{
			name: "Codex organization candidate and lead by id",
			args: []string{"--lead-reviewer", "codex:gpt-6-sol", "--lead-reviewer-provider", codexOrgID, "--provider-id", "b=" + codexOrgID},
			want: map[string]any{
				"candidates":    codexCandidates(),
				"lead_reviewer": map[string]any{"harness": "codex", "model": "gpt-6-sol", "provider": codexOrgID},
			},
		},
		{
			name: "Codex organization cross reviewer by id",
			args: []string{"--lead-reviewer", "claude:sonnet", "--cross-reviewer", "gpt-6-sol", "--cross-reviewer-provider", codexOrgID},
			want: map[string]any{
				"candidates":     candidates(""),
				"lead_reviewer":  map[string]any{"harness": "claude", "model": "sonnet"},
				"cross_reviewer": map[string]any{"model": "gpt-6-sol", "provider": codexOrgID},
			},
		},
		{
			name: "ids pass through without reading the provider list",
			args: []string{"--lead-reviewer", "claude:sonnet", "--lead-reviewer-provider", orgID, "--provider-id", "a=" + orgID},
			want: map[string]any{
				"candidates":    candidates(orgID),
				"lead_reviewer": map[string]any{"harness": "claude", "model": "sonnet", "provider": orgID},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			want["repo_id"], want["issue_iid"] = evalTestRepo, float64(7)
			var listed, created atomic.Int32
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/me/providers":
					listed.Add(1)
					_, _ = io.WriteString(w, listing)
				case r.Method == http.MethodPost && r.URL.Path == "/api/evals":
					created.Add(1)
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read create body: %v", err)
					}
					var got map[string]any
					if err := json.Unmarshal(raw, &got); err != nil {
						t.Errorf("decode create body: %v", err)
					}
					if value, _ := got["idempotency_key"].(string); uuid.Validate(value) != nil {
						t.Errorf("expected generated idempotency key UUID, got %q", value)
					}
					delete(got, "idempotency_key")
					// Equality over the whole decoded body: ids only, no field beyond the documented request shape.
					if !reflect.DeepEqual(got, want) {
						t.Errorf("create payload = %#v, want %#v", got, want)
					}
					// Nothing about the definition itself travels: not its name, endpoint, mode or key state.
					lowered := strings.ToLower(string(raw))
					for _, leak := range []string{orgName, orgURL, "operator_key", "credential_mode", "base_url", "has_key", "key_enabled"} {
						if strings.Contains(lowered, strings.ToLower(leak)) {
							t.Errorf("create body carries %q: %s", leak, raw)
						}
					}
					_, _ = io.WriteString(w, `{}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}, false, append(append([]string{}, base...), tc.args...)...)
			if code != uzicli.ExitOK {
				t.Fatalf("create exit=%d, stderr=%q", code, stderr)
			}
			if created.Load() != 1 {
				t.Errorf("create requests = %d, want 1", created.Load())
			}
			if listed.Load() != tc.listCalls {
				t.Errorf("provider list reads = %d, want %d", listed.Load(), tc.listCalls)
			}
		})
	}
}

func TestEvalPublicationCommands(t *testing.T) {
	for _, tc := range []struct {
		command, method, request string
		flags                    []string
	}{
		{"get", http.MethodGet, "", nil},
		{"configure", http.MethodPut, `{"revision":0,"draft_pr_enabled":false}`, []string{"--revision", "0", "--draft-pr-enabled=false"}},
		{"configure", http.MethodPut, `{"revision":1,"draft_pr_enabled":true,"expected_checks":[{"app_id":8,"name":" test, linux: amd64 "},{"app_id":2,"name":"unit tests"}]}`,
			[]string{"--revision", "1", "--draft-pr-enabled=true", "--check", "8: test, linux: amd64 ", "--check", "2:unit tests"}},
		{"configure", http.MethodPut, `{"revision":2,"draft_pr_enabled":true,"expected_checks":[]}`,
			[]string{"--revision", "2", "--draft-pr-enabled=true", "--check="}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := append([]string{"publication", tc.command, "--repo", evalTestRepo}, tc.flags...)
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.request || r.Method != tc.method || r.URL.Path != "/api/evals/publication/"+evalTestRepo {
					t.Errorf("policy request: %s %s %q (%v)", r.Method, r.URL.Path, body, err)
				}
				_, _ = io.WriteString(w, `{"repo_id":"`+evalTestRepo+`","revision":1,"draft_pr_enabled":false}`)
			}, false, args...)
			if code != uzicli.ExitOK || !strings.Contains(out, "draft_pr_enabled") {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestEvalVerifyPublicationCleanupCommand(t *testing.T) {
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) != 0 || r.Method != http.MethodPost ||
			r.URL.Path != "/api/evals/publication/verify-cleanup/"+evalTestRepo {
			t.Errorf("verify cleanup request: %s %s %q (%v)", r.Method, r.URL.Path, body, err)
		}
		_, _ = io.WriteString(w, `{"publication_id":"`+evalTestRepo+`","stage":"released"}`)
	}, false, "publication", "verify-cleanup", evalTestRepo)
	if code != uzicli.ExitOK || !strings.Contains(out, "released") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestEvalCreatePublishOverride(t *testing.T) {
	for _, mode := range []string{"local", "draft-pr"} {
		t.Run(mode, func(t *testing.T) {
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				var req evalCreateRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Publish != mode {
					t.Errorf("publication override %q (%v)", req.Publish, err)
				}
				_, _ = io.WriteString(w, `{}`)
			}, false, "create", "--repo", evalTestRepo, "--issue", "42",
				"--candidate", "a=codex:model", "--candidate", "b=claude:model",
				"--lead-reviewer", "claude:sonnet", "--publish", mode)
			if code != uzicli.ExitOK {
				t.Fatalf("code=%d stderr=%q", code, stderr)
			}
		})
	}
}

func TestEvalConfirmRefreshedPublication(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/evals/"+evalTestID {
					_, _ = io.WriteString(w, `{"revision":7,"admission_summary":{"grading":{"endpoint":"https://example.test","max_runs":2,"max_pairwise_runs":2}}}`)
					return
				}
				var req evalConfirmRequest
				if r.Method != http.MethodPost || r.URL.Path != "/api/evals/"+evalTestID+"/confirm" ||
					json.NewDecoder(r.Body).Decode(&req) != nil || req.Revision != 7 || !req.ConfirmGrading || !req.ConfirmPairwiseGrading {
					t.Errorf("unexpected confirm request: %s %s %+v", r.Method, r.URL.Path, req)
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"id":"`+evalTestID+`","revision":8,"status":"draft","admission_summary":{"publication":{"mode":"local","reason":"repository_opted_out"}}}`)
			}, false, "confirm", evalTestID, "--revision", "7", "--confirm-grading", "--confirm-pairwise-grading")
			if code != uzicli.ExitConflict || !strings.Contains(out, "repository_opted_out") || !strings.Contains(stderr, "refreshed summary") {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestEvalPublicationReportRendering(t *testing.T) {
	reservationRow := regexp.MustCompile(`(?m)^.*Publication reservation[ \t]+pending.*$`)
	const summary = `{"publication":{"expected_check_pairs":[{"app_id":7,"name":"unit tests"}]}}`
	for _, tc := range []struct {
		name    string
		pending bool
	}{{"hints present", true}, {"hints absent", false}} {
		for _, jsonOutput := range []bool{false, true} {
			reservation, awaiting := ``, ``
			if tc.pending {
				reservation = `"publication_reservation_pending":true,`
				awaiting = `,"awaiting_observation":true`
			}
			args := []string{"report", evalTestID}
			if jsonOutput {
				args = append(args, "--json")
			}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/evals/"+evalTestID+"/report" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				_, _ = io.WriteString(w, `{"id":"`+evalTestID+`","status":"completed","revision":2,`+reservation+`"admission_summary":`+summary+
					`,"publications":[{"ci_on_live_target":{"published_base_sha":"baseline","checks":[{"app_id":7,"name":"unit tests","status":"ungraded"`+awaiting+`}]}}],"publication_ci_notice":"CI on live target may miss a move and return between polls."}`)
			}, false, args...)
			if code != uzicli.ExitOK {
				t.Fatalf("code=%d stderr=%q", code, stderr)
			}
			for _, want := range []string{"expected_check_pairs", "unit tests", "published_base_sha", "ungraded", "CI on live target", "between polls"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %q in %q", want, out)
				}
			}
			if jsonOutput {
				if got := strings.Contains(out, "publication_reservation_pending"); got != tc.pending {
					t.Fatalf("json passthrough of reservation key = %v: %q", got, out)
				}
				if got := strings.Contains(out, "awaiting_observation"); got != tc.pending {
					t.Fatalf("json passthrough of awaiting key = %v: %q", got, out)
				}
				continue
			}
			if tc.pending {
				if !reservationRow.MatchString(out) {
					t.Fatalf("human output lacks a reservation row with label and value together: %q", out)
				}
			} else if strings.Contains(out, "Publication reservation") {
				t.Fatalf("human output shows a reservation row without the field: %q", out)
			}
			if tc.pending && !strings.Contains(out, "awaiting_observation") {
				t.Fatalf("human output drops nested awaiting_observation: %q", out)
			}
		}
	}
}

const evalTestIssueIID = 4814

func TestEvalListShowsRepoAndIssueColumns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   string
		present bool
	}{
		{"fields present", `{"evals":[{"id":"` + evalTestID + `","repo_id":"` + evalTestRepo + `","issue_iid":4814,"status":"completed"}]}`, true},
		{"older server omits fields", `{"evals":[{"id":"` + evalTestID + `","status":"completed"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.reply)
			}, false, "list")
			if code != uzicli.ExitOK || stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) != 2 {
				t.Fatalf("expected a header and one row: %q", out)
			}
			header, row := strings.Fields(lines[0]), strings.Fields(lines[1])
			if strings.Join(header[:3], " ") != "Eval Repo Issue" {
				t.Fatalf("header is missing the Repo and Issue columns: %q", lines[0])
			}
			if tc.present {
				if len(row) < 4 || row[0] != evalTestID || row[1] != evalTestRepo || row[2] != fmt.Sprint(evalTestIssueIID) || row[3] != "completed" {
					t.Fatalf("row does not carry the repo and issue: %q", lines[1])
				}
			} else if len(row) != 2 || row[0] != evalTestID || row[1] != "completed" {
				t.Fatalf("an older server must leave the Repo and Issue cells empty: %q", lines[1])
			}
		})
	}
}

func TestEvalGetShowsRepoAndIssueRowsWhenPresent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra string
		repo  bool
		issue bool
	}{
		{"both", `,"repo_id":"` + evalTestRepo + `","issue_iid":4814`, true, true},
		{"older server", ``, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"id":"`+evalTestID+`","status":"draft","revision":1`+tc.extra+`}`)
			}, false, "get", evalTestID)
			if code != uzicli.ExitOK || stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			if got := evalHasRow(out, "Repo", evalTestRepo); got != tc.repo {
				t.Errorf("Repo row present=%v, want %v in %q", got, tc.repo, out)
			}
			if got := evalHasRow(out, "Issue", fmt.Sprint(evalTestIssueIID)); got != tc.issue {
				t.Errorf("Issue row present=%v, want %v in %q", got, tc.issue, out)
			}
			if !evalHasRow(out, "Eval", evalTestID) || !evalHasRow(out, "Status", "draft") {
				t.Errorf("get lost its base rows: %q", out)
			}
		})
	}
}

func TestEvalGetJSONIsAPassThroughWithRepoAndIssue(t *testing.T) {
	const body = `{"id":"` + evalTestID + `","repo_id":"` + evalTestRepo + `","issue_iid":4814,"status":"draft","revision":1}`
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}, false, "get", evalTestID, "--json")
	if code != uzicli.ExitOK || stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	var got, want any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not JSON: %q", out)
	}
	_ = json.Unmarshal([]byte(body), &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("--json changed the server body: %q", out)
	}
}

func TestEvalSharedHumanOutputDoesNotGainRepoOrIssueRows(t *testing.T) {
	const reply = `{"id":"` + evalTestID + `","repo_id":"` + evalTestRepo + `","issue_iid":4814,"status":"draft","revision":1}`
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"report", []string{"report", evalTestID}},
		{"cancel", []string{"cancel", evalTestID}},
		{"confirm", []string{"confirm", evalTestID, "--revision", "1"}},
		{"create", []string{"create", "--repo", evalTestRepo, "--issue", "4814", "--candidate", "a=claude:sonnet", "--candidate", "b=codex:gpt-5", "--lead-reviewer", "claude:opus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, reply)
			}, false, tc.args...)
			if code != uzicli.ExitOK {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			if !evalHasRow(out, "Eval", evalTestID) {
				t.Fatalf("expected the shared eval table in %q", out)
			}
			if evalHasRow(out, "Repo", evalTestRepo) || evalHasRow(out, "Issue", "4814") {
				t.Errorf("%s human output gained Repo or Issue rows: %q", tc.name, out)
			}
		})
	}
}

// evalHasRow reports whether the two-column human table has a row whose label and value match.
func evalHasRow(out, label, value string) bool {
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == label && fields[1] == value {
			return true
		}
	}
	return false
}
