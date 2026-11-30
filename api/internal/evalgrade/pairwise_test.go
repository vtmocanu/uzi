package evalgrade

import (
	"strings"
	"testing"
)

func TestFoldPreferences(t *testing.T) {
	values := []string{"X", "Y", "tie", "unknown"}
	want := [4][4]string{
		{"inconsistent", "a", "inconsistent", "unknown"},
		{"b", "inconsistent", "inconsistent", "unknown"},
		{"inconsistent", "inconsistent", "tie", "unknown"},
		{"unknown", "unknown", "unknown", "unknown"},
	}
	for i, forward := range values {
		for j, reverse := range values {
			t.Run(forward+"/"+reverse, func(t *testing.T) {
				if got := FoldPreferences(forward, reverse); got != want[i][j] {
					t.Fatalf("outcome %q, want %q", got, want[i][j])
				}
			})
		}
	}
}

func TestDecodePairwiseResult(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"preference", `{"rubric_version":1,"preference":"X"}`, true},
		{"abstain", `{"rubric_version":1,"preference":"unknown"}`, true},
		{"mismatch", `{"rubric_version":1,"preference":"unknown","reason":"artifact_mismatch"}`, true},
		{"single", `{"rubric_version":1,"verdict":"unknown","reason":"artifact_mismatch"}`, false},
		{"reason on winner", `{"rubric_version":1,"preference":"Y","reason":"artifact_mismatch"}`, false},
		{"non-worker reason", `{"rubric_version":1,"preference":"unknown","reason":"spend_threshold"}`, false},
		{"null reason", `{"rubric_version":1,"preference":"unknown","reason":null}`, false},
		{"decimal version", `{"rubric_version":1.0,"preference":"tie"}`, false},
		{"duplicate", `{"rubric_version":1,"preference":"X","preference":"Y"}`, false},
		{"trailing", `{"rubric_version":1,"preference":"X"} {}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodePairwiseResult([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatalf("decode error %v, valid %v", err, tc.valid)
			}
		})
	}
	if _, err := DecodeSingleResult([]byte(`{"rubric_version":1,"preference":"unknown","reason":"artifact_mismatch"}`)); err == nil {
		t.Fatal("single decoder accepted pairwise result")
	}
}

func TestPairwisePromptBudget(t *testing.T) {
	const want = "Frozen title:\nIssue\n\nFrozen task:\nTask\n\nProposal X:\nfirst\n\nProposal Y:\nsecond"
	if got, ok := PairwisePrompt("Issue", "Task", []byte("first"), []byte("second")); !ok || got != want {
		t.Fatalf("unexpected prompt %q", got)
	}
	half := []byte(strings.Repeat("a", MaxPromptBytes/2))
	if _, ok := PairwisePrompt("Issue", "Task", half, half); ok {
		t.Fatal("accepted two patches whose combined size exhausts the budget")
	}
}
