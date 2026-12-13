package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func evalPairedCreateArgs(extra ...string) []string {
	return append([]string{"create", "--repo", evalTestRepo, "--issue", "42",
		"--candidate", "a=codex:model", "--candidate", "b=claude:model", "--lead-reviewer", "claude:opus"}, extra...)
}

func TestEvalCreatePairedFlagControlsRequestBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		wantOn bool
	}{
		{"paired", evalPairedCreateArgs("--paired"), true},
		{"sequential by default", evalPairedCreateArgs(), false},
		{"explicit false", evalPairedCreateArgs("--paired=false"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw []byte
			code, _, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ = io.ReadAll(r.Body)
				_, _ = io.WriteString(w, `{}`)
			}, false, tc.args...)
			if code != uzicli.ExitOK {
				t.Fatalf("code=%d stderr=%q", code, stderr)
			}
			// Assert on the raw JSON: an older server rejects an unknown "paired"
			// field, so a sequential create must not send the key at all.
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(raw, &keys); err != nil {
				t.Fatalf("request body is not JSON: %q", raw)
			}
			value, present := keys["paired"]
			if tc.wantOn {
				if !present || string(value) != "true" {
					t.Fatalf(`paired create must send "paired":true, body=%s`, raw)
				}
			} else if present {
				t.Fatalf(`sequential create must omit "paired", body=%s`, raw)
			}
		})
	}
}

func TestEvalAdmissionModeRow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary string
		want    string
	}{
		{"paired", `{"paired":true,"max_trials":2}`, "paired (A and B together)"},
		{"sequential", `{"paired":false,"max_trials":2}`, "sequential"},
		{"older server omits the key", `{"max_trials":2}`, ""},
		{"no summary", ``, ""},
		{"null summary", `null`, ""},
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
				// "Admission summary" is the unrelated heading above the raw JSON.
				if rest, ok := strings.CutPrefix(line, "Admission "); ok && line != "Admission summary" {
					row = strings.TrimSpace(rest)
				}
			}
			if row != tc.want {
				t.Fatalf("Admission row = %q, want %q in %q", row, tc.want, out)
			}
		})
	}
}
