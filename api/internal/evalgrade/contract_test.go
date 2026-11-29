package evalgrade

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSinglePromptBudget(t *testing.T) {
	prefix, ok := SinglePrompt("Title", "Task", nil)
	if !ok {
		t.Fatal("empty patch did not fit")
	}
	patch := []byte(strings.Repeat("a", MaxPromptBytes-len(systemBrief)-len(prefix)-2) + "é")
	if got, ok := SinglePrompt("Title", "Task", patch); !ok || len(got)+len(systemBrief) != MaxPromptBytes {
		t.Fatalf("exactly at the byte limit: len=%d ok=%t", len(got), ok)
	}
	if _, ok := SinglePrompt("Title", "Task", append(patch, 'a')); ok {
		t.Fatal("oversized prompt accepted")
	}
	if _, ok := SinglePrompt("Title", "Task", []byte{0xff}); ok {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestDecodeSingleResultScorePresence(t *testing.T) {
	const raw = `{
	  "rubric_version":1, "verdict":"pass",
	  "criteria":{
	    "solves_issue":{"score":5,"evidence":"Observed functionality"},
	    "acceptance_criteria":{"score":5,"evidence":"All ACs covered"},
	    "correctness":{"score":null,"evidence":"Untested path"},
	    "tests":{"score":4,"evidence":"Focused verification"},
	    "scope_discipline":{"score":5,"evidence":"Scoped changes"},
	    "maintainability":{"score":4,"evidence":"Simple structure"}
	  }, "findings":[]
	}`
	result, err := DecodeSingleResult([]byte(raw))
	if err != nil || string(result.Criteria["correctness"].Score) != "null" {
		t.Fatalf("explicit null: %+v, %v", result, err)
	}
	for _, test := range []struct {
		name string
		raw  string
	}{
		{"omitted score", strings.Replace(raw, `"score":null,`, "", 1)},
		{"out of bounds", strings.Replace(raw, `"score":null`, `"score":6`, 1)},
		{"line break", strings.Replace(raw, "Untested path", `Untested\npath`, 1)},
		{"trailing value", raw + " null"},
		{"malformed", "{"},
		{"oversized", raw + strings.Repeat(" ", MaxResultBytes)},
		{"pairwise field", strings.Replace(raw, `"findings":[]`, `"findings":[],"preference":"X"`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeSingleResult(json.RawMessage(test.raw)); err == nil {
				t.Fatal("malformed result accepted")
			}
		})
	}
}
