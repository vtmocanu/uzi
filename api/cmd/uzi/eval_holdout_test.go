package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func writeHoldoutManifest(t *testing.T, manifest string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "holdout.json")
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEvalHoldoutSet(t *testing.T) {
	const secret = "private test source"
	manifest := "{ \"files\": [{ \"content\": \"" + secret + "\" }] }\n"
	path := writeHoldoutManifest(t, manifest)
	for _, tc := range []struct {
		status int
		code   int
	}{
		{http.StatusOK, uzicli.ExitOK},
		{http.StatusUnprocessableEntity, uzicli.ExitUsage},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != "/api/evals/"+evalTestID+"/holdout" ||
					r.Header.Get("Authorization") != "Bearer uzc_test" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected holdout upload request: %s %s", r.Method, r.URL.Path)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != manifest {
					t.Error("request did not preserve the manifest bytes")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":"`+secret+`","reason":"`+secret+`"}`)
			}, false, "holdout", "set", evalTestID, path)
			if code != tc.code || strings.Contains(out+stderr, secret) {
				t.Errorf("exit = %d, want %d, or output exposed holdout contents", code, tc.code)
			}
		})
	}
}

func TestEvalHoldoutSetRejectsOversizedFile(t *testing.T) {
	manifest := "{}" + strings.Repeat(" ", evalholdout.MaxBundleBytes-1)
	path := writeHoldoutManifest(t, manifest)
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("oversized manifest reached server")
		w.WriteHeader(http.StatusBadRequest)
	}, false, "holdout", "set", evalTestID, path)
	if code != uzicli.ExitUsage || !strings.Contains(stderr, "larger than") {
		t.Errorf("exit = %d, stderr = %q", code, stderr)
	}
}

const evalHoldoutAttempt = "7be64e6e-6bb2-40de-950e-0af57065f512"

func TestEvalHoldoutVerify(t *testing.T) {
	const path = "/api/evals/" + evalTestID + "/holdout"
	const response = `{"attempt_id":"` + evalHoldoutAttempt + `","verification":"pending","version":2,"revision":3,"files":[{"content":"private test source"}]}`
	const result = `{"attempt_id":"` + evalHoldoutAttempt + `","verification":"red","version":2,"revision":3}`
	for _, mode := range []string{"POST metadata", "empty response"} {
		t.Run(mode, func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer uzc_test" || r.ContentLength != 0 {
					t.Error("unexpected verification headers or body")
				}
				switch {
				case r.Method == http.MethodPost && r.URL.Path == path+"/verify":
					w.WriteHeader(http.StatusAccepted)
					if mode == "POST metadata" {
						_, _ = io.WriteString(w, response)
					}
				case r.Method == http.MethodGet && r.URL.Path == path && r.URL.Query().Get("attempt") == evalHoldoutAttempt:
					_, _ = io.WriteString(w, result)
				default:
					t.Errorf("unexpected verification request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}, false, "holdout", "verify", evalTestID, "--json")
			if mode == "empty response" {
				if code == uzicli.ExitOK || !strings.Contains(stderr, "missing holdout verification coordinates") {
					t.Errorf("exit = %d, expected refusal without coordinates", code)
				}
				return
			}
			if code != uzicli.ExitOK || !strings.Contains(out, `"verification": "red"`) ||
				!strings.Contains(out, `"version": 2`) || !strings.Contains(out, `"revision": 3`) ||
				strings.Contains(out+stderr, "private test source") {
				t.Errorf("exit = %d, expected public holdout metadata only", code)
			}
		})
	}
}

type holdoutTestTransport func(*http.Request) (*http.Response, error)

func (roundTrip holdoutTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return roundTrip(r)
}

func TestEvalHoldoutVerifyPollsThroughLaunchDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := fakeEnv(nil)
		started := time.Now()
		requests := 0
		const pending = `{"attempt_id":"` + evalHoldoutAttempt + `","verification":"pending","version":2,"revision":3}`
		const red = `{"attempt_id":"` + evalHoldoutAttempt + `","verification":"red","version":2,"revision":3}`
		client := &http.Client{Timeout: 30 * time.Second, Transport: holdoutTestTransport(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			if r.Method == http.MethodPost {
				return &http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader(pending))}, nil
			}
			requests++
			body := pending
			// The server admits launch just before the 300-second preparation
			// deadline and can accept results for another 185 seconds.
			if time.Since(started) >= 483*time.Second {
				body = red
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		env.NewClient = func(uzicli.Settings) uzicli.Client {
			return &uzicli.HTTPClient{BaseURL: "https://api.example.test", Token: "uzc_test", HTTP: client}
		}
		out, _, code := runCLI(t, env, "eval", "holdout", "verify", evalTestID, "--json")
		if code != uzicli.ExitOK || requests < 2 || !strings.Contains(out, `"verification": "red"`) {
			t.Fatalf("late valid settlement did not appear after polling, exit=%d", code)
		}
	})
}

func TestEvalHoldoutVerifyDistinguishesRetryFromExhaustion(t *testing.T) {
	for _, reason := range []string{"holdout_teardown_pending", "holdout_verification_attempts_exhausted"} {
		t.Run(reason, func(t *testing.T) {
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"reason":"`+reason+`","error":"private diagnostic"}`)
			}, false, "holdout", "verify", evalTestID)
			if code != uzicli.ExitConflict || !strings.Contains(stderr, reason) || strings.Contains(out+stderr, "private diagnostic") {
				t.Fatal("private retry status was not exposed by its closed reason")
			}
		})
	}
}

func TestEvalDeleteReportsPendingHoldoutCleanup(t *testing.T) {
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/evals/"+evalTestID {
			t.Error("unexpected deletion request")
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"reason":"holdout_teardown_pending","error":"holdout cleanup is pending"}`)
	}, false, "delete", evalTestID)
	if code != uzicli.ExitConflict || !strings.Contains(stderr, "holdout_teardown_pending") {
		t.Fatal("delete did not expose the retryable holdout cleanup status")
	}
}

func TestEvalHoldoutVerifyRejectsStaleOrRevokedResult(t *testing.T) {
	for _, result := range []string{
		`{"attempt_id":"` + evalHoldoutAttempt + `","verification":"revoked","version":2,"revision":3}`,
		`{"attempt_id":"` + evalHoldoutAttempt + `","verification":"red","version":3,"revision":4}`,
		`{"attempt_id":"11111111-2222-4333-8444-555555555555","verification":"red","version":2,"revision":3}`,
	} {
		code, _, _ := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"attempt_id":"`+evalHoldoutAttempt+`","verification":"pending","version":2,"revision":3}`)
				return
			}
			_, _ = io.WriteString(w, result)
		}, false, "holdout", "verify", evalTestID, "--json")
		if code == uzicli.ExitOK {
			t.Fatal("verification accepted a revoked or replacement result")
		}
	}
}

func TestEvalHoldoutVerifyHidesServerErrors(t *testing.T) {
	const secret = "private test source"
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/evals/"+evalTestID+"/holdout/verify" {
			t.Errorf("unexpected verification request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"`+secret+`","reason":"`+secret+`"}`)
	}, false, "holdout", "verify", evalTestID)
	if code != uzicli.ExitConflict || !strings.Contains(stderr, "HTTP 409") || strings.Contains(out+stderr, secret) {
		t.Errorf("exit = %d, expected a sanitized HTTP conflict", code)
	}
}

func TestAdminHoldoutImageReadOnly(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const adminToken = "uza_test"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/admin/holdout-images" {
			t.Errorf("unexpected admin request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+adminToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"digests":["`+digest+`"]}`)
	}))
	t.Cleanup(srv.Close)
	env := httpEnv(srv)
	_, _, code := runCLI(t, env, "admin", "holdout-image", "list")
	if code != uzicli.ExitAuth {
		t.Fatalf("owner token exit = %d, want %d", code, uzicli.ExitAuth)
	}
	env.NewClient = func(uzicli.Settings) uzicli.Client {
		return &uzicli.HTTPClient{BaseURL: srv.URL, Token: adminToken, HTTP: srv.Client()}
	}
	out, stderr, code := runCLI(t, env, "admin", "holdout-image", "list", "--json")
	if code != uzicli.ExitOK || !strings.Contains(out, `"digests": [`) || !strings.Contains(out, digest) {
		t.Errorf("exit = %d, stdout = %q, stderr = %q", code, out, stderr)
	}
	root := newRootCmd(env)
	group, _, err := root.Find([]string{"admin", "holdout-image"})
	if err != nil || group.Name() != "holdout-image" {
		t.Fatal("missing holdout-image command group")
	}
	children := group.Commands()
	if len(children) != 1 || children[0].Name() != "list" {
		t.Error("holdout-image must expose only the list command")
	}
}
