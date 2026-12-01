package main

import (
	"io"
	"net/http"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func TestEvalWeightsSetCommand(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut || r.URL.Path != "/api/evals/weights" ||
			string(body) != `{"quality":33.33,"cost":0.01,"active_time":50}` {
			t.Errorf("unexpected weights request %s %s %s (%v)", r.Method, r.URL, body, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}
	code, out, stderr := runEvalTest(t, handler, false, "weights", "set", "--quality", "33.33", "--cost", "0.01", "--active-time", "50")
	if code != uzicli.ExitOK || out != "Saved eval comparison weights\n" {
		t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
	}
}

func TestEvalCompareUnknownCostGolden(t *testing.T) {
	const response = `{
		"candidates":[
			{"label":"a","estimates":{"quality":{"value":4,"n":1},"cost_usd":{"value":0,"n":1},"active_ms":{"value":100,"n":1}}},
			{"label":"b","estimates":{"quality":{"value":4,"n":1},"cost_usd":{"value":null,"n":0},"active_ms":{"value":100,"n":1}}}
		],
		"trade_off":{"descriptive":true,"non_dominated":["a"],"unknown_cost":["b"]},
		"composite":{"descriptive":true,"status":"available","weight_source":"saved",
			"weights":{"quality":60,"cost":20,"active_time":20},
			"effective_weights":{"quality":0.75,"cost":0,"active_time":0.25},
			"dropped_terms":["cost"],"scores":[0.8125,0.8125]}
	}`
	const want = "Quality–cost trade-offs (descriptive estimates)\n" +
		"  a  quality 4 (n=1 issues), cost (USD) 0 (n=1 issues), active time (ms) 100 (n=1 issues)\n" +
		"  b  quality 4 (n=1 issues), cost (USD) unknown, active time (ms) 100 (n=1 issues)\n" +
		"  Non-dominated  a\n" +
		"  Unknown cost  b\n" +
		"Composite (descriptive estimates)  available\n" +
		"  Weights (saved, out of 100)  quality 60, cost 20, active time 20\n" +
		"  Effective weights  quality 0.75, cost 0, active time 0.25\n" +
		"  Dropped terms  cost\n" +
		"  a  0.8125\n" +
		"  b  0.8125\n"

	code, out, stderr := runEvalTest(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, response)
	}, false, "compare", evalTestID)
	if code != uzicli.ExitOK || out != want {
		t.Fatalf("code=%d out=%q stderr=%q, want %q", code, out, stderr, want)
	}
}
