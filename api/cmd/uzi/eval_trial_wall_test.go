package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func TestEvalCreateTrialWallFlagControlsRequestBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string // "" means the key must be absent
	}{
		{"five hours", evalPairedCreateArgs("--trial-wall", "5h"), "18000"},
		{"explicit default is still sent", evalPairedCreateArgs("--trial-wall", "2h"), "7200"},
		{"omitted", evalPairedCreateArgs(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The handler runs on the server goroutine: hand the body over a channel.
			bodies := make(chan []byte, 1)
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies <- body
				_, _ = io.WriteString(w, `{}`)
			}, false, tc.args...)
			if code != uzicli.ExitOK {
				t.Fatalf("code=%d stderr=%q", code, stderr)
			}
			var raw []byte
			select {
			case raw = <-bodies:
			default:
				t.Fatal("eval create sent no request")
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(raw, &keys); err != nil {
				t.Fatalf("request body is not JSON: %q", raw)
			}
			value, present := keys["trial_wall_seconds"]
			if tc.want == "" {
				if present {
					t.Fatalf(`omitted flag must not send "trial_wall_seconds", body=%s`, raw)
				}
				return
			}
			if !present || string(value) != tc.want {
				t.Fatalf(`want "trial_wall_seconds":%s, body=%s`, tc.want, raw)
			}
		})
	}
}

func TestEvalCreateTrialWallRejectsInvalidDuration(t *testing.T) {
	for _, value := range []string{"90.5s", "0", "-1h"} {
		t.Run(value, func(t *testing.T) {
			var sent atomic.Bool
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				sent.Store(true)
				_, _ = io.WriteString(w, `{}`)
			}, false, evalPairedCreateArgs("--trial-wall="+value)...)
			if code != uzicli.ExitUsage {
				t.Fatalf("code=%d want %d stderr=%q", code, uzicli.ExitUsage, stderr)
			}
			if sent.Load() {
				t.Fatal("an invalid --trial-wall must not reach the server")
			}
		})
	}
}

func TestEvalTrialTimeLimitRow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary string
		want    string
	}{
		{"five hours", `{"trial_wall_seconds":18000,"max_trials":2}`, "5h0m0s"},
		{"odd seconds", `{"trial_wall_seconds":1801}`, "30m1s"},
		{"key absent", `{"max_trials":2}`, ""},
		{"no summary", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"` + evalTestID + `","status":"draft","revision":1`
			if tc.summary != "" {
				body += `,"admission_summary":` + tc.summary
			}
			body += `}`
			code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, body)
			}, false, "get", evalTestID)
			if code != uzicli.ExitOK || stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
			}
			var row string
			for _, line := range strings.Split(out, "\n") {
				if rest, ok := strings.CutPrefix(line, "Trial time limit"); ok {
					row = strings.TrimSpace(rest)
				}
			}
			if row != tc.want {
				t.Fatalf("Trial time limit row = %q, want %q in %q", row, tc.want, out)
			}
		})
	}
}
