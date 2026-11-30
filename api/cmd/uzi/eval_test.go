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
	"strings"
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
	const summary = `{"publication":{"expected_check_pairs":[{"app_id":7,"name":"unit tests"}]}}`
	for _, jsonOutput := range []bool{false, true} {
		code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/evals/"+evalTestID+"/report" {
				t.Errorf("unexpected request %s", r.URL.Path)
			}
			_, _ = io.WriteString(w, `{"id":"`+evalTestID+`","status":"completed","revision":2,"admission_summary":`+summary+
				`,"publications":[{"ci_on_live_target":{"published_base_sha":"baseline","checks":[{"app_id":7,"name":"unit tests","status":"ungraded"}]}}],"publication_ci_notice":"CI on live target may miss a move and return between polls."}`)
		}, jsonOutput, "report", evalTestID)
		if code != uzicli.ExitOK {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
		for _, want := range []string{"expected_check_pairs", "unit tests", "published_base_sha", "ungraded", "CI on live target", "between polls"} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q in %q", want, out)
			}
		}
	}
}
