package main

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func TestEvalCompareCommand(t *testing.T) {
	const descriptive = `{"pass_rate_difference_status":"insufficient data","candidates":[{"label":"a","fingerprint":"one","passes":2,"n":3,"pass_rate":0.66666667,"pass_interval":{"lower":0.2077,"upper":0.9385}},{"label":"b","fingerprint":"two","passes":3,"n":3,"pass_rate":1,"pass_interval":{"lower":0.4385,"upper":1}}]}`
	const separated = `{"candidates":[{"label":"a"},{"label":"b"}],"quality":{"n":5,"mean":1,"interval":{"lower":0.5,"upper":1.5},"better_candidate":"a"}}`
	fingerprint := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, key, value, response, want string
		args                             []string
	}{
		{
			"one eval", "ids", evalTestID, descriptive,
			"a  2/3 passes (66.7%, 95% Wilson 20.8% to 93.8%), 0 ungraded, 0 pending\n" +
				"b  3/3 passes (100.0%, 95% Wilson 43.9% to 100.0%), 0 ungraded, 0 pending\n" +
				"Pass-rate difference  insufficient data\n",
			[]string{evalTestID, evalTestID},
		},
		{
			"metric winner", "fingerprint", fingerprint, separated,
			"Quality  better candidate a (5 paired issues, mean difference (a minus b) 1, 95% bootstrap 0.5 to 1.5)\n",
			[]string{"--fingerprint", strings.ToUpper(fingerprint)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/evals/compare" || r.URL.Query().Get(tc.key) != tc.value {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				_, _ = io.WriteString(w, tc.response)
			}
			code, out, stderr := runEvalTest(t, handler, false, append([]string{"compare"}, tc.args...)...)
			if code != uzicli.ExitOK || out != tc.want {
				t.Fatalf("code=%d out=%q stderr=%q, want %q", code, out, stderr, tc.want)
			}
			code, out, stderr = runEvalTest(t, handler, false, append([]string{"compare", "--json"}, tc.args...)...)
			var got, want any
			if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &got) != nil ||
				json.Unmarshal([]byte(tc.response), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("code=%d JSON=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestEvalCompareSingleLine(t *testing.T) {
	const response = `{"pass_rate_difference_status":"insufficient\ndata\tfrom API"}`
	handler := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, response)
	}
	code, out, stderr := runEvalTest(t, handler, false, "compare", evalTestID)
	if code != uzicli.ExitOK || out != "Pass-rate difference  insufficient data from API\n" {
		t.Fatalf("comparison text escaped its line: code=%d out=%q stderr=%q", code, out, stderr)
	}
	code, out, stderr = runEvalTest(t, handler, false, "compare", evalTestID, "--json")
	var raw struct {
		Status string `json:"pass_rate_difference_status"`
	}
	if code != uzicli.ExitOK || json.Unmarshal([]byte(out), &raw) != nil || raw.Status != "insufficient\ndata\tfrom API" {
		t.Fatalf("comparison JSON changed: code=%d out=%q stderr=%q", code, out, stderr)
	}
}
