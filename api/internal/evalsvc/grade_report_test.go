package evalsvc

import "testing"

func TestCountGradedTrial(t *testing.T) {
	nonempty := int64(50)
	empty := int64(0)
	stopped := "spend_threshold"
	for _, tc := range []struct {
		name                                          string
		trial                                         TrialView
		verdict                                       string
		passes, denominator, infra, ungraded, pending int
	}{
		{name: "grade_pass", trial: TrialView{Status: "completed", PatchSize: &nonempty}, verdict: "pass", passes: 1, denominator: 1},
		{name: "grade_fail", trial: TrialView{Status: "completed", PatchSize: &nonempty}, verdict: "fail", denominator: 1},
		{name: "grade_unknown", trial: TrialView{Status: "completed", PatchSize: &nonempty}, verdict: "unknown", ungraded: 1},
		{name: "failure_precedes_unknown", trial: TrialView{Status: "failed"}, verdict: "unknown", denominator: 1},
		{name: "empty_patch", trial: TrialView{Status: "completed", PatchSize: &empty}, denominator: 1},
		{name: "infra", trial: TrialView{Status: "infra_failure"}, infra: 1},
		{name: "missing_result", trial: TrialView{Status: "completed", PatchSize: &nonempty}, pending: 1},
		{name: "unstarted", trial: TrialView{Status: "not_started"}, pending: 1},
		{name: "admission_stopped", trial: TrialView{Status: "not_started", FailureReason: &stopped}, denominator: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got CandidateReport
			countGradedTrial(&got, tc.trial, tc.verdict)
			if got.Passes != tc.passes || got.Denominator != tc.denominator || got.InfrastructureFailures != tc.infra ||
				got.Ungraded != tc.ungraded || got.Pending != tc.pending {
				t.Fatalf("counts = %+v", got)
			}
		})
	}
}
