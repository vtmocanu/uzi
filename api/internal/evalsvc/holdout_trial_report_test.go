package evalsvc

import "testing"

func TestJoinedHoldoutVerdict(t *testing.T) {
	empty, changed := int64(0), int64(10)
	for _, tc := range []struct {
		name, model, holdout, want string
		patch                      *int64
	}{
		{"pass", "pass", "pass", "pass", &changed},
		{"holdout fail", "pass", "fail", "fail", &changed},
		{"model fail", "fail", "pass", "fail", &changed},
		{"incomplete model", "unknown", "fail", "ungraded", &changed},
		{"overlay conflict", "pass", "ungradable", "ungraded", &changed},
		{"empty pending", "unknown", "pending", "ungraded", &empty},
		{"empty ungradable", "unknown", "ungradable", "ungraded", &empty},
		{"empty gradable", "unknown", "pass", "fail", &empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trial := TrialView{Status: "completed", Holdout: &TrialHoldoutReport{Verdict: tc.holdout}, PatchSize: tc.patch}
			got := joinedHoldoutVerdict(trial, tc.model)
			if got != tc.want {
				t.Fatalf("joined = %s, want %s", got, tc.want)
			}
			trial.JoinedVerdict = &got
			var counts CandidateReport
			countJoinedHoldoutTrial(&counts, trial)
			if tc.want == "ungraded" && (counts.Ungraded != 1 || counts.Denominator != 0 || counts.Passes != 0) {
				t.Fatalf("wrong ungraded counts: %+v", counts)
			}
			if tc.want == "pass" && (counts.Passes != 1 || counts.Denominator != 1) {
				t.Fatalf("wrong pass counts: %+v", counts)
			}
			if tc.want == "fail" && (counts.Passes != 0 || counts.Denominator != 1) {
				t.Fatalf("wrong fail counts: %+v", counts)
			}
		})
	}
	var unattached CandidateReport
	countGradedTrial(&unattached, TrialView{Status: "completed", PatchSize: &empty}, "unknown")
	if unattached.Denominator != 1 || unattached.Ungraded != 0 {
		t.Fatal("unattached grading changed")
	}
}
