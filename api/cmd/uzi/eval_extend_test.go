package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// evalExtendedView is the 200 body of an extension: a running eval with one pending extension and one
// running trial at 87% of its extended limit.
const evalExtendedView = `{"id":"` + evalTestID + `","status":"running","revision":3,
"admission_summary":{"trial_wall_seconds":7200},
"wall_extensions":[{"id":"` + evalTestRepo + `","seconds":3600,"created_at":"2026-12-15T10:00:00Z","wall_seconds_after":10800,"delivery":"pending"}],
"effective_trial_wall_seconds":10800,"near_limit_percent":85,
"trials":[{"id":"` + evalTestTrial + `","candidate":"a","ordinal":1,"status":"running",
"time_limit":{"started_at":"2026-12-15T08:00:00Z","deadline_at":"2026-12-15T11:00:00Z","wall_seconds":10800,"used_percent":87,"near_limit":true,"extension_delivery":"pending"}}]}`

const (
	evalExtendContendedBody = `{"error":"the eval is busy; retry the extension with the same idempotency key","reason":"eval_extend_contended"}`
	evalExtendPath          = "/api/evals/" + evalTestID + "/extend"
)

// evalExtendCall is one extension request as the server saw it.
type evalExtendCall struct {
	method, path, auth, contentType string
	body                            map[string]any
}

func (c evalExtendCall) key() string {
	key, _ := c.body["idempotency_key"].(string)
	return key
}

func decodeEvalExtendCall(t *testing.T, r *http.Request) evalExtendCall {
	t.Helper()
	call := evalExtendCall{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type")}
	raw, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(raw, &call.body); err != nil {
		t.Errorf("extend body is not a JSON object: %q", raw)
	}
	return call
}

// dropEvalConnection closes the connection under the request without answering it: the server may have
// recorded the extension, and the client never learns.
func dropEvalConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Error("the test server cannot hijack the connection")
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	_ = conn.Close()
}

// stubEvalExtendSleep replaces the retry wait and returns the waits it was asked for.
func stubEvalExtendSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	old := evalExtendSleep
	evalExtendSleep = func(_ context.Context, d time.Duration) { waits = append(waits, d) }
	t.Cleanup(func() { evalExtendSleep = old })
	return &waits
}

// evalExtendServer answers every extension request with handle and keeps the calls, oldest first.
type evalExtendServer struct {
	mu    sync.Mutex
	calls []evalExtendCall
}

func (s *evalExtendServer) record(t *testing.T, r *http.Request) (evalExtendCall, int) {
	call := decodeEvalExtendCall(t, r)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
	return call, len(s.calls)
}

func (s *evalExtendServer) seen() []evalExtendCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]evalExtendCall(nil), s.calls...)
}

func (s *evalExtendServer) keys() []string {
	var keys []string
	for _, call := range s.seen() {
		keys = append(keys, call.key())
	}
	return keys
}

func writeEvalRefusal(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func TestEvalExtendPostsSecondsAndAGeneratedKey(t *testing.T) {
	for _, tc := range []struct {
		by      string
		seconds float64
		line    string
	}{
		{"1h30m", 5400, "Extended eval " + evalTestID + " by 1h30m0s."},
		{"1d", 86400, "Extended eval " + evalTestID + " by 24h0m0s."},
		{"60s", 60, "Extended eval " + evalTestID + " by 1m0s."},
	} {
		t.Run(tc.by, func(t *testing.T) {
			waits := stubEvalExtendSleep(t)
			server := &evalExtendServer{}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				server.record(t, r)
				_, _ = io.WriteString(w, evalExtendedView)
			}, false, "extend", evalTestID, "--by", tc.by)
			if code != uzicli.ExitOK {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			calls := server.seen()
			if len(calls) != 1 {
				t.Fatalf("want one request, got %d", len(calls))
			}
			call := calls[0]
			if call.method != http.MethodPost || call.path != evalExtendPath || call.auth != "Bearer uzc_test" || call.contentType != "application/json" {
				t.Errorf("unexpected request: %+v", call)
			}
			if call.body["seconds"] != tc.seconds || len(call.body) != 2 {
				t.Errorf("body = %v, want seconds %v and a key only", call.body, tc.seconds)
			}
			if uuid.Validate(call.key()) != nil {
				t.Errorf("want a generated UUID key, got %q", call.key())
			}
			if want := "idempotency key: " + call.key() + "\n"; stderr != want {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
			if !strings.Contains(out, tc.line) {
				t.Errorf("stdout lacks %q: %q", tc.line, out)
			}
			if len(*waits) != 0 {
				t.Errorf("a first-try success waited %v", *waits)
			}
		})
	}
}

func TestEvalExtendGeneratesAFreshKeyPerInvocation(t *testing.T) {
	server := &evalExtendServer{}
	handler := func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		_, _ = io.WriteString(w, evalExtendedView)
	}
	for range 2 {
		if code, out, stderr := runEvalTest(t, handler, false, "extend", evalTestID, "--by", "1h"); code != uzicli.ExitOK {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
		}
	}
	keys := server.keys()
	if len(keys) != 2 || keys[0] == keys[1] {
		t.Fatalf("two invocations must not share a key: %v", keys)
	}
}

func TestEvalExtendExplicitKeyIsSentAndPrinted(t *testing.T) {
	server := &evalExtendServer{}
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		_, _ = io.WriteString(w, evalExtendedView)
	}, false, "extend", evalTestID, "--by", "1h", "--idempotency-key", "owner key 7")
	if code != uzicli.ExitOK {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if keys := server.keys(); len(keys) != 1 || keys[0] != "owner key 7" {
		t.Errorf("keys = %q, want the explicit key", keys)
	}
	if stderr != "idempotency key: owner key 7\n" {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestEvalExtendPrintsTheKeyBeforeTheFirstRequest(t *testing.T) {
	var stderr syncBuffer
	atRequest := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case atRequest <- stderr.String():
		default:
		}
		_, _ = io.WriteString(w, evalExtendedView)
	}))
	t.Cleanup(server.Close)
	env := httpEnv(server)
	var stdout syncBuffer
	env.Stdout, env.Stderr = &stdout, &stderr
	if code := Main(env, []string{"eval", "extend", evalTestID, "--by", "1h", "--idempotency-key", "k-first"}); code != uzicli.ExitOK {
		t.Fatalf("code=%d stderr=%q", code, stderr.String())
	}
	select {
	case got := <-atRequest:
		if got != "idempotency key: k-first\n" {
			t.Errorf("stderr when the request arrived = %q, want the key line", got)
		}
	default:
		t.Fatal("the request never reached the server")
	}
}

func TestEvalExtendJSONPrintsTheViewAndKeepsStdoutClean(t *testing.T) {
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, evalExtendedView)
	}, false, "extend", evalTestID, "--by", "1h", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	var view struct {
		Effective  int64             `json:"effective_trial_wall_seconds"`
		Extensions []json.RawMessage `json:"wall_extensions"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil || view.Effective != 10800 || len(view.Extensions) != 1 {
		t.Fatalf("stdout is not the extended view: %v %q", err, out)
	}
	if !strings.HasPrefix(stderr, "idempotency key: ") {
		t.Errorf("stderr = %q, want the key line", stderr)
	}
}

func TestEvalExtendQuietPrintsNothingOnStdout(t *testing.T) {
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, evalExtendedView)
	}, false, "extend", evalTestID, "--by", "1h", "--quiet")
	if code != uzicli.ExitOK || out != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
}

func TestEvalExtendRejectsBadInputBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"below the minimum", []string{"extend", evalTestID, "--by", "59s"}},
		{"zero", []string{"extend", evalTestID, "--by", "0"}},
		{"negative", []string{"extend", evalTestID, "--by", "-1h"}},
		{"sub-second", []string{"extend", evalTestID, "--by", "500ms"}},
		{"unparseable", []string{"extend", evalTestID, "--by", "soon"}},
		{"missing --by", []string{"extend", evalTestID}},
		{"missing eval id", []string{"extend", "--by", "1h"}},
		{"eval id is not a UUID", []string{"extend", "not-a-uuid", "--by", "1h"}},
		{"extra argument", []string{"extend", evalTestID, evalTestID, "--by", "1h"}},
		{"empty key", []string{"extend", evalTestID, "--by", "1h", "--idempotency-key="}},
		{"key with a control character", []string{"extend", evalTestID, "--by", "1h", "--idempotency-key", "a\nb"}},
		{"key with an edge space", []string{"extend", evalTestID, "--by", "1h", "--idempotency-key", " a"}},
		{"key over 100 bytes", []string{"extend", evalTestID, "--by", "1h", "--idempotency-key", strings.Repeat("k", 101)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &evalExtendServer{}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				server.record(t, r)
				_, _ = io.WriteString(w, evalExtendedView)
			}, false, tc.args...)
			if code != uzicli.ExitUsage {
				t.Errorf("code=%d, want usage %d; stdout=%q stderr=%q", code, uzicli.ExitUsage, out, stderr)
			}
			if n := len(server.seen()); n != 0 {
				t.Errorf("a usage error must not reach the server, got %d request(s)", n)
			}
			if strings.Contains(stderr, "idempotency key:") {
				t.Errorf("a usage error must not print a key: %q", stderr)
			}
		})
	}
}

// A server that records the extension, drops the first connection, then answers eval_extend_contended
// gets the same key twice more, and the extension is recorded once.
func TestEvalExtendRetriesTheSameKeyAfterALostReply(t *testing.T) {
	waits := stubEvalExtendSleep(t)
	server := &evalExtendServer{}
	recorded := map[string]bool{}
	var mu sync.Mutex
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		call, n := server.record(t, r)
		mu.Lock()
		defer mu.Unlock()
		switch n {
		case 1:
			recorded[call.key()] = true
			dropEvalConnection(t, w)
		case 2:
			writeEvalRefusal(w, http.StatusConflict, evalExtendContendedBody)
		default:
			if !recorded[call.key()] {
				t.Errorf("a replay arrived with a key the server never recorded: %q", call.key())
			}
			_, _ = io.WriteString(w, evalExtendedView)
		}
	}, false, "extend", evalTestID, "--by", "1h")
	if code != uzicli.ExitOK {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	keys := server.keys()
	if len(keys) != 3 || keys[0] != keys[1] || keys[1] != keys[2] || uuid.Validate(keys[0]) != nil {
		t.Fatalf("want one UUID key on all three requests, got %q", keys)
	}
	if len(recorded) != 1 {
		t.Errorf("the extension was recorded %d times, want once", len(recorded))
	}
	if strings.Count(stderr, "idempotency key: "+keys[0]) != 1 || strings.Contains(stderr, "may have been recorded") {
		t.Errorf("stderr = %q, want the key once and no failure hint on success", stderr)
	}
	if !strings.HasPrefix(stderr, "idempotency key: ") {
		t.Errorf("the key must be printed first: %q", stderr)
	}
	if len(*waits) != 2 {
		t.Fatalf("waits = %v, want one per retry", *waits)
	}
	for _, d := range *waits {
		if d <= 0 || d > freshResumeMaxBackoff {
			t.Errorf("wait %v is not within (0, %v]", d, freshResumeMaxBackoff)
		}
	}
	if !strings.Contains(out, "Extended eval") {
		t.Errorf("stdout = %q, want the success line", out)
	}
}

func TestEvalExtendGivesUpAfterTwoRetriesAndNamesTheKey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*testing.T, http.ResponseWriter)
		code  int
	}{
		{"every connection is dropped", dropEvalConnection, uzicli.ExitUnreachable},
		{"the eval stays contended", func(_ *testing.T, w http.ResponseWriter) {
			writeEvalRefusal(w, http.StatusConflict, evalExtendContendedBody)
		}, uzicli.ExitConflict},
		{"a gateway fails without a reason", func(_ *testing.T, w http.ResponseWriter) {
			writeEvalRefusal(w, http.StatusBadGateway, `upstream down`)
		}, uzicli.ExitUnreachable},
		{"the server sheds load without a reason", func(_ *testing.T, w http.ResponseWriter) {
			writeEvalRefusal(w, http.StatusTooManyRequests, `slow down`)
		}, uzicli.ExitUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubEvalExtendSleep(t)
			server := &evalExtendServer{}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				server.record(t, r)
				tc.serve(t, w)
			}, false, "extend", evalTestID, "--by", "1h")
			keys := server.keys()
			if len(keys) != 3 || keys[0] != keys[1] || keys[1] != keys[2] {
				t.Fatalf("want three requests with one key, got %q", keys)
			}
			if code != tc.code || out != "" {
				t.Errorf("code=%d stdout=%q, want code %d and no stdout; stderr=%q", code, out, tc.code, stderr)
			}
			if want := "the extension may have been recorded; re-run with --idempotency-key " + keys[0]; !strings.Contains(stderr, want) {
				t.Errorf("stderr lacks %q: %q", want, stderr)
			}
			if len(*waits) != 2 {
				t.Errorf("waits = %v, want two", *waits)
			}
		})
	}
}

func TestEvalExtendKeepsTheCallersKeyOnRetryAndQuotesItInTheHint(t *testing.T) {
	stubEvalExtendSleep(t)
	server := &evalExtendServer{}
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		dropEvalConnection(t, w)
	}, false, "extend", evalTestID, "--by", "1h", "--idempotency-key", "owner's key")
	if code != uzicli.ExitUnreachable {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, key := range server.keys() {
		if key != "owner's key" {
			t.Errorf("a retry sent key %q", key)
		}
	}
	if want := `re-run with --idempotency-key 'owner'\''s key'`; !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the shell-quoted key %q: %q", want, stderr)
	}
}

// A key starting with '=' is a command path to zsh when pasted bare, so a re-run would send a different key
// and extend a second time: the hint must quote it.
func TestEvalExtendQuotesAnEqualsLeadingKeyInTheHint(t *testing.T) {
	stubEvalExtendSleep(t)
	server := &evalExtendServer{}
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		dropEvalConnection(t, w)
	}, false, "extend", evalTestID, "--by", "1h", "--idempotency-key", "=ls")
	if code != uzicli.ExitUnreachable {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, key := range server.keys() {
		if key != "=ls" {
			t.Errorf("a retry sent key %q", key)
		}
	}
	if want := "re-run with --idempotency-key '=ls'"; !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the shell-quoted key %q: %q", want, stderr)
	}
}

func TestEvalExtendDoesNotRetryADecidedRefusal(t *testing.T) {
	// Every one of these is the server's own answer. A retry cannot change it, so there is exactly one
	// request, no wait, and no claim that the extension may have been recorded.
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   int
		want   []string
	}{
		{"invalid request", 400, `{"error":"invalid eval extension body","reason":"invalid_eval_request"}`, uzicli.ExitUsage, []string{"invalid_eval_request"}},
		{"unauthorized with a reason", 401, `{"error":"unauthorized","reason":"session_expired"}`, uzicli.ExitAuth, []string{"session_expired"}},
		{"forbidden with a reason", 403, `{"error":"forbidden","reason":"not_the_owner"}`, uzicli.ExitAuth, []string{"not_the_owner"}},
		{"not found", 404, `{"error":"eval not found"}`, uzicli.ExitNotFound, nil},
		{"idempotency conflict", 409, `{"error":"the key was used for a different request","reason":"eval_idempotency_conflict"}`, uzicli.ExitConflict, []string{"eval_idempotency_conflict"}},
		{"state conflict", 409, `{"error":"the eval is not running","reason":"eval_state_conflict"}`, uzicli.ExitConflict, []string{"eval_state_conflict"}},
		{"disabled", 409, `{"error":"not enabled on this instance","reason":"eval_extend_disabled"}`, uzicli.ExitConflict, []string{"eval_extend_disabled"}},
		{"wall exceeded", 409, `{"error":"a trial already failed","reason":"eval_extend_wall_exceeded","limit_seconds":7200,"room_seconds":0}`, uzicli.ExitConflict, []string{"eval_extend_wall_exceeded", "limit 2h0m0s", "room left 0s"}},
		{"deadline passed", 409, `{"error":"a running trial is past its limit","reason":"eval_extend_deadline_passed","limit_seconds":7200,"room_seconds":0}`, uzicli.ExitConflict, []string{"eval_extend_deadline_passed"}},
		{"worker unsupported", 409, `{"error":"a worker does not support it","reason":"eval_extend_worker_unsupported"}`, uzicli.ExitConflict, []string{"eval_extend_worker_unsupported"}},
		{"cap disabled", 409, `{"error":"turned off","reason":"eval_extend_cap_disabled","limit_seconds":0,"room_seconds":0}`, uzicli.ExitConflict, []string{"eval_extend_cap_disabled"}},
		{"over the cap", 409, `{"error":"over the cap","reason":"eval_extend_over_cap","limit_seconds":3600,"room_seconds":0}`, uzicli.ExitConflict, []string{"eval_extend_over_cap", "limit 1h0m0s"}},
		{"over the ceiling", 409, `{"error":"over the ceiling","reason":"eval_extend_over_ceiling","limit_seconds":18000,"room_seconds":3600}`, uzicli.ExitConflict, []string{"eval_extend_over_ceiling", "limit 5h0m0s, room left 1h0m0s"}},
		{"over the timer limit", 409, `{"error":"over the timer","reason":"eval_extend_over_timer_limit","limit_seconds":2147483,"room_seconds":10}`, uzicli.ExitConflict, []string{"eval_extend_over_timer_limit"}},
		{"a 409 with an unknown reason", 409, `{"error":"something new","reason":"eval_extend_future"}`, uzicli.ExitConflict, []string{"eval_extend_future"}},
		{"a 409 with no body", 409, ``, uzicli.ExitConflict, []string{"Conflict"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubEvalExtendSleep(t)
			server := &evalExtendServer{}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				server.record(t, r)
				writeEvalRefusal(w, tc.status, tc.body)
			}, false, "extend", evalTestID, "--by", "1h")
			if n := len(server.seen()); n != 1 {
				t.Errorf("want one request, got %d", n)
			}
			if code != tc.code || out != "" {
				t.Errorf("code=%d stdout=%q, want code %d and no stdout; stderr=%q", code, out, tc.code, stderr)
			}
			if len(*waits) != 0 {
				t.Errorf("a decided refusal waited %v", *waits)
			}
			if strings.Contains(stderr, "may have been recorded") {
				t.Errorf("a decided refusal must not suggest the extension was recorded: %q", stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %q", want, stderr)
				}
			}
		})
	}
}

func TestEvalExtendEveryConflictExitsFive(t *testing.T) {
	for _, reason := range []string{
		"eval_extend_disabled", "eval_extend_contended", "eval_extend_wall_exceeded", "eval_extend_deadline_passed",
		"eval_extend_worker_unsupported", "eval_extend_cap_disabled", "eval_extend_over_cap", "eval_extend_over_ceiling",
		"eval_extend_over_timer_limit", "eval_idempotency_conflict", "eval_state_conflict",
	} {
		t.Run(reason, func(t *testing.T) {
			stubEvalExtendSleep(t)
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				writeEvalRefusal(w, http.StatusConflict, `{"error":"refused","reason":"`+reason+`"}`)
			}, false, "extend", evalTestID, "--by", "1h")
			if code != uzicli.ExitConflict {
				t.Errorf("code=%d, want %d; stderr=%q", code, uzicli.ExitConflict, stderr)
			}
		})
	}
}

func TestEvalExtendAServerErrorWithAReasonIsNotRetriedButMayHaveCommitted(t *testing.T) {
	waits := stubEvalExtendSleep(t)
	server := &evalExtendServer{}
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		writeEvalRefusal(w, http.StatusInternalServerError, `{"error":"commit failed","reason":"store_unavailable"}`)
	}, false, "extend", evalTestID, "--by", "1h")
	keys := server.keys()
	if len(keys) != 1 || len(*waits) != 0 {
		t.Fatalf("requests=%d waits=%v, want one request and no wait", len(keys), *waits)
	}
	if code != uzicli.ExitUnreachable || !strings.Contains(stderr, "re-run with --idempotency-key "+keys[0]) {
		t.Errorf("code=%d stderr=%q, want exit %d and the key to re-run with", code, stderr, uzicli.ExitUnreachable)
	}
}

// A 401 or 403 with no server reason (a session, CSRF or read-only refusal) says nothing about whether the
// extension was recorded, so the failure names the key to re-run with. It is reported after its one attempt:
// only a transport failure and eval_extend_contended are retried. A 401 or 403 that carries a reason is the
// server's own decision and keeps no hint (TestEvalExtendDoesNotRetryADecidedRefusal).
func TestEvalExtendAReasonlessAuthRefusalNamesTheKeyAndIsNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"401 with an error and no reason", 401, `{"error":"unauthorized"}`, "eval HTTP 401: unauthorized"},
		{"403 with an error and no reason", 403, `{"error":"read-only credential"}`, "eval HTTP 403: read-only credential"},
		{"401 with an empty reason", 401, `{"error":"unauthorized","reason":""}`, "eval HTTP 401: unauthorized"},
		{"401 with no body", 401, ``, "eval HTTP 401: Unauthorized"},
		{"403 with a body that is not JSON", 403, `<html>forbidden</html>`, "eval HTTP 403: Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := stubEvalExtendSleep(t)
			server := &evalExtendServer{}
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				server.record(t, r)
				writeEvalRefusal(w, tc.status, tc.body)
			}, false, "extend", evalTestID, "--by", "1h")
			keys := server.keys()
			if len(keys) != 1 || len(*waits) != 0 {
				t.Fatalf("requests=%d waits=%v, want one request and no wait", len(keys), *waits)
			}
			if code != uzicli.ExitAuth || out != "" {
				t.Errorf("code=%d stdout=%q, want the auth exit %d and no stdout; stderr=%q", code, out, uzicli.ExitAuth, stderr)
			}
			if want := "the extension may have been recorded; re-run with --idempotency-key " + keys[0]; !strings.Contains(stderr, want) {
				t.Errorf("stderr lacks %q: %q", want, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr lacks the server's answer %q: %q", tc.want, stderr)
			}
		})
	}
}

// The hint of a reasonless 401 quotes a key the caller named the same way a retried failure does, so the
// pasted re-run sends the same key.
func TestEvalExtendAReasonlessAuthRefusalQuotesTheCallersKey(t *testing.T) {
	server := &evalExtendServer{}
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		writeEvalRefusal(w, http.StatusUnauthorized, `{"error":"unauthorized"}`)
	}, false, "extend", evalTestID, "--by", "1h", "--idempotency-key", "owner's key")
	if keys := server.keys(); code != uzicli.ExitAuth || len(keys) != 1 || keys[0] != "owner's key" {
		t.Fatalf("code=%d keys=%q stderr=%q", code, keys, stderr)
	}
	if want := `re-run with --idempotency-key 'owner'\''s key'`; !strings.Contains(stderr, want) {
		t.Errorf("stderr lacks the shell-quoted key %q: %q", want, stderr)
	}
}

func TestEvalExtendADecidedRefusalAfterALostReplyStillNamesTheKey(t *testing.T) {
	waits := stubEvalExtendSleep(t)
	server := &evalExtendServer{}
	code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		if _, n := server.record(t, r); n == 1 {
			dropEvalConnection(t, w)
			return
		}
		writeEvalRefusal(w, http.StatusConflict, `{"error":"over the cap","reason":"eval_extend_over_cap","limit_seconds":3600,"room_seconds":0}`)
	}, false, "extend", evalTestID, "--by", "2h")
	keys := server.keys()
	if len(keys) != 2 || keys[0] != keys[1] || len(*waits) != 1 {
		t.Fatalf("keys=%q waits=%v, want a retry with the same key", keys, *waits)
	}
	if code != uzicli.ExitConflict {
		t.Errorf("code=%d, want %d", code, uzicli.ExitConflict)
	}
	for _, want := range []string{"eval_extend_over_cap", "the extension may have been recorded; re-run with --idempotency-key " + keys[0]} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q: %q", want, stderr)
		}
	}
}

func TestEvalExtendStopsRetryingWhenTheContextEnds(t *testing.T) {
	waits := stubEvalExtendSleep(t)
	server := &evalExtendServer{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.record(t, r)
		cancel()
		dropEvalConnection(t, w)
	}))
	t.Cleanup(httpServer.Close)
	env := httpEnv(httpServer)
	var stdout, stderr syncBuffer
	env.Stdout, env.Stderr = &stdout, &stderr
	code := mainContext(ctx, env, []string{"eval", "extend", evalTestID, "--by", "1h"})
	keys := server.keys()
	if len(keys) != 1 || len(*waits) != 0 {
		t.Fatalf("requests=%d waits=%v, want one request and no retry after the context ended", len(keys), *waits)
	}
	if code != uzicli.ExitUnreachable {
		t.Errorf("exit code = %d, want %d; stderr=%q", code, uzicli.ExitUnreachable, stderr.String())
	}
	if want := "re-run with --idempotency-key " + keys[0]; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr lacks %q: %q", want, stderr.String())
	}
}

// Main cuts a failure line at 200 characters. The key to re-run with must survive a server message long
// enough to be cut, and a key at the largest size the command accepts.
func TestEvalExtendTheKeySurvivesALongServerMessage(t *testing.T) {
	stubEvalExtendSleep(t)
	for _, tc := range []struct{ name, key string }{
		{"generated key", ""},
		{"longest named key", strings.Repeat("k", 100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"extend", evalTestID, "--by", "1h"}
			if tc.key != "" {
				args = append(args, "--idempotency-key", tc.key)
			}
			server := &evalExtendServer{}
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				if _, n := server.record(t, r); n == 1 {
					dropEvalConnection(t, w)
					return
				}
				writeEvalRefusal(w, http.StatusConflict,
					`{"error":"`+strings.Repeat("a long refusal ", 40)+`","reason":"eval_extend_over_ceiling","limit_seconds":18000,"room_seconds":3600}`)
			}, false, args...)
			keys := server.keys()
			if code != uzicli.ExitConflict || len(keys) != 2 {
				t.Fatalf("code=%d requests=%d stderr=%q", code, len(keys), stderr)
			}
			if want := "the extension may have been recorded; re-run with --idempotency-key " + keys[0]; !strings.Contains(stderr, want) {
				t.Errorf("stderr lacks %q: %q", want, stderr)
			}
		})
	}
}

func TestEvalStatusErrorCarriesTheServersReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		code    int
		reason  string
		message string
	}{
		{"typed conflict", 409, `{"error":"busy","reason":"eval_extend_contended"}`, uzicli.ExitConflict, "eval_extend_contended", "eval HTTP 409: busy (eval_extend_contended)"},
		{"typed bad request", 400, `{"error":"bad body","reason":"invalid_eval_request"}`, uzicli.ExitUsage, "invalid_eval_request", "eval HTTP 400: bad body (invalid_eval_request)"},
		{"typed server error", 500, `{"error":"boom","reason":"store_unavailable"}`, uzicli.ExitUnreachable, "store_unavailable", "eval HTTP 500: boom (store_unavailable)"},
		{"reason equal to the error", 409, `{"error":"eval_state_conflict","reason":"eval_state_conflict"}`, uzicli.ExitConflict, "eval_state_conflict", "eval HTTP 409: eval_state_conflict"},
		{"no reason", 409, `{"error":"state changed"}`, uzicli.ExitConflict, "", "eval HTTP 409: state changed"},
		{"not JSON", 502, `<html>`, uzicli.ExitUnreachable, "", "eval HTTP 502: Bad Gateway"},
		// A 429 with no reason is unreachable, like a 5xx, so `uzi eval extend` retries it (eval_extend.go postEvalExtend).
		{"rate limited, no reason", 429, `{"error":"slow down"}`, uzicli.ExitUnreachable, "", "eval HTTP 429: slow down"},
		{"no body", 404, ``, uzicli.ExitNotFound, "", "eval HTTP 404: Not Found"},
		{"limit and room", 409, `{"error":"over","reason":"eval_extend_over_ceiling","limit_seconds":18000,"room_seconds":3600}`, uzicli.ExitConflict, "eval_extend_over_ceiling", "eval HTTP 409: over (eval_extend_over_ceiling) [limit 5h0m0s, room left 1h0m0s]"},
		{"limit only", 409, `{"error":"over","reason":"eval_extend_cap_disabled","limit_seconds":0}`, uzicli.ExitConflict, "eval_extend_cap_disabled", "eval HTTP 409: over (eval_extend_cap_disabled) [limit 0s]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := evalStatusError(tc.status, []byte(tc.body))
			var exit *uzicli.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("want an ExitError, got %T", err)
			}
			if exit.Code != tc.code || exit.Reason != tc.reason || exit.Error() != tc.message {
				t.Errorf("got code=%d reason=%q message=%q, want code=%d reason=%q message=%q",
					exit.Code, exit.Reason, exit.Error(), tc.code, tc.reason, tc.message)
			}
		})
	}
	if err := evalStatusError(409, nil); err.(*uzicli.ExitError).Reason != "" {
		t.Error("a nil body (a private request) must carry no reason")
	}
}
