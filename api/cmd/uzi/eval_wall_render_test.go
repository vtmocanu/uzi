package main

import (
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// wallViewJSON is an eval view with the trial wall fields the owner's extensions add. extensions and trials
// are JSON arrays; effective is the effective limit in seconds, "" to leave the key out.
func wallViewJSON(extensions, effective, trials string) string {
	body := `{"id":"` + evalTestID + `","status":"running","revision":3,"admission_summary":{"trial_wall_seconds":7200}`
	if extensions != "" {
		body += `,"wall_extensions":` + extensions
	}
	if effective != "" {
		body += `,"effective_trial_wall_seconds":` + effective + `,"near_limit_percent":85`
	}
	if trials != "" {
		body += `,"trials":` + trials
	}
	return body + `}`
}

func wallTrialJSON(candidate string, ordinal int, timeLimit string) string {
	trial := `{"id":"` + evalTestTrial + `","candidate":"` + candidate + `","ordinal":` + strconv.Itoa(ordinal) + `,"status":"running"`
	if timeLimit != "" {
		trial += `,"time_limit":` + timeLimit
	}
	return trial + `}`
}

func wallTimeLimitJSON(used int, near bool, delivery string) string {
	text := `{"started_at":"2026-12-15T08:00:00Z","deadline_at":"2026-12-15T11:00:00Z","wall_seconds":10800,"used_percent":` +
		strconv.Itoa(used) + `,"near_limit":` + strconv.FormatBool(near)
	if delivery != "" {
		text += `,"extension_delivery":"` + delivery + `"`
	}
	return text + `}`
}

// evalOutRows returns the value of every table row whose label is label, in order.
func evalOutRows(out, label string) []string {
	var rows []string
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, label+" "); ok {
			rows = append(rows, strings.TrimSpace(rest))
		}
	}
	return rows
}

func renderEvalWall(t *testing.T, verb, body string) string {
	t.Helper()
	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}, false, verb, evalTestID)
	if code != uzicli.ExitOK || stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	return out
}

func TestEvalGetRendersEachExtensionAndItsDeliveryState(t *testing.T) {
	body := wallViewJSON(`[
{"id":"`+evalTestRepo+`","seconds":3600,"created_at":"2026-12-15T10:00:00Z","wall_seconds_after":10800,"delivery":"applied"},
{"id":"`+evalTestRepo+`","seconds":1800,"created_at":"2026-12-15T10:30:00Z","wall_seconds_after":12600,"delivery":"pending"},
{"id":"`+evalTestRepo+`","seconds":600,"created_at":"2026-12-15T10:45:00.5Z","wall_seconds_after":13200,"delivery":"failed"}]`,
		"13200", "")
	for _, verb := range []string{"get", "report"} {
		t.Run(verb, func(t *testing.T) {
			out := renderEvalWall(t, verb, body)
			if got, want := evalOutRows(out, "Extended trial time limit"), []string{"3h40m0s"}; !reflect.DeepEqual(got, want) {
				t.Errorf("Extended trial time limit rows = %q, want %q in %q", got, want, out)
			}
			want := []string{
				"+1h0m0s at 2026-12-15T10:00:00Z (applied)",
				"+30m0s at 2026-12-15T10:30:00Z (pending)",
				"+10m0s at 2026-12-15T10:45:00Z (failed)",
			}
			if got := evalOutRows(out, "Limit extension"); !reflect.DeepEqual(got, want) {
				t.Errorf("Limit extension rows = %q, want %q in %q", got, want, out)
			}
			if got := evalOutRows(out, "Trial time limit"); !reflect.DeepEqual(got, []string{"2h0m0s"}) {
				t.Errorf("the original limit row changed: %q in %q", got, out)
			}
		})
	}
}

func TestEvalGetRendersExtensionTimesInUTC(t *testing.T) {
	out := renderEvalWall(t, "get", wallViewJSON(
		`[{"id":"x","seconds":600,"created_at":"2026-12-15T12:00:00+02:00","wall_seconds_after":7800,"delivery":"applied"}]`, "7800", ""))
	if got, want := evalOutRows(out, "Limit extension"), []string{"+10m0s at 2026-12-15T10:00:00Z (applied)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Limit extension rows = %q, want %q in %q", got, want, out)
	}
}

func TestEvalGetRendersEachRunningTrialsUseOfItsLimit(t *testing.T) {
	trials := `[` + strings.Join([]string{
		wallTrialJSON("a", 1, wallTimeLimitJSON(87, true, "")),
		wallTrialJSON("b", 1, wallTimeLimitJSON(42, false, "pending")),
		wallTrialJSON("a", 2, wallTimeLimitJSON(10, false, "failed")),
		wallTrialJSON("b", 2, wallTimeLimitJSON(10, false, "applied")),
		wallTrialJSON("a", 3, wallTimeLimitJSON(91, true, "pending")),
		wallTrialJSON("b", 3, ""),
	}, ",") + `]`
	out := renderEvalWall(t, "get", wallViewJSON("", "", trials))
	hint := " · extend: uzi eval extend " + evalTestID + " --by <duration>"
	for label, want := range map[string]string{
		"Trial a#1 time used": "87% of 3h0m0s (near limit)" + hint,
		"Trial b#1 time used": "42% of 3h0m0s · extension pending",
		"Trial a#2 time used": "10% of 3h0m0s · extension failed",
		"Trial b#2 time used": "10% of 3h0m0s",
		"Trial a#3 time used": "91% of 3h0m0s (near limit) · extension pending" + hint,
	} {
		if got := evalOutRows(out, label); !reflect.DeepEqual(got, []string{want}) {
			t.Errorf("%s = %q, want %q in %q", label, got, want, out)
		}
	}
	if rows := evalOutRows(out, "Trial b#3 time used"); len(rows) != 0 {
		t.Errorf("a trial with no time limit got a row: %q", rows)
	}
	// The trials JSON still carries each time_limit.
	for _, want := range []string{`"time_limit"`, `"used_percent": 87`, `"extension_delivery": "pending"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the trials JSON lacks %q in %q", want, out)
		}
	}
}

func TestEvalGetShowsNoWallRowsWithoutExtensionsOrTimeLimits(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"an older server", wallViewJSON("", "", "")},
		{"no extensions yet", wallViewJSON(`[]`, "7200", `[`+wallTrialJSON("a", 1, "")+`]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := renderEvalWall(t, "get", tc.body)
			for _, label := range []string{"Extended trial time limit", "Limit extension", "Trial a#1 time used"} {
				if rows := evalOutRows(out, label); len(rows) != 0 {
					t.Errorf("%s rows = %q, want none in %q", label, rows, out)
				}
			}
			if rows := evalOutRows(out, "Trial time limit"); !reflect.DeepEqual(rows, []string{"2h0m0s"}) {
				t.Errorf("Trial time limit = %q in %q", rows, out)
			}
		})
	}
}

func TestEvalGetSurvivesUnexpectedWallFields(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"extensions are not a list", wallViewJSON(`"soon"`, "10800", "")},
		{"seconds is not a number", wallViewJSON(`[{"seconds":"x","delivery":"applied"}]`, "10800", "")},
		{"trial limit is not an object", wallViewJSON("", "", `[{"id":"t","time_limit":7}]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := renderEvalWall(t, "get", tc.body)
			if rows := evalOutRows(out, "Status"); !reflect.DeepEqual(rows, []string{"running"}) {
				t.Errorf("the rest of the view is gone: %q", out)
			}
			if rows := evalOutRows(out, "Limit extension"); len(rows) != 0 {
				t.Errorf("a malformed list rendered rows: %q", rows)
			}
		})
	}
}

func TestEvalGetNeutralisesServerTextAndHugeSeconds(t *testing.T) {
	body := wallViewJSON(`[{"id":"x","seconds":9223372036854775807,"created_at":"yesterday\u001b[2J","delivery":"ap\u001b[31mplied"}]`,
		"9223372036854775807", `[{"id":"t","candidate":"a\u001b]0;x\u0007","ordinal":1,"time_limit":`+wallTimeLimitJSON(5, false, "")+`}]`)
	out := renderEvalWall(t, "get", body)
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") {
		t.Fatalf("terminal control bytes reached stdout: %q", out)
	}
	if got := evalOutRows(out, "Extended trial time limit"); !reflect.DeepEqual(got, []string{"9223372036854775807s"}) {
		t.Errorf("huge limit = %q, want plain seconds", got)
	}
	if got := evalOutRows(out, "Limit extension"); len(got) != 1 || !strings.HasPrefix(got[0], "+9223372036854775807s at yesterday") {
		t.Errorf("Limit extension rows = %q", got)
	}
}
