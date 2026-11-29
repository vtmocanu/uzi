package evalsvc

import (
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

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

func TestGradeIdentityPrefersObservedProviderModel(t *testing.T) {
	row := store.ListEvalGradeIdentitiesRow{
		TrialHarness: "claude", TrialProviderBound: true,
		TrialRequestedModel: pgconv.Text("sonnet"), TrialObservedModel: pgconv.Text("runtime-model"),
		TrialProviderUrl: pgconv.Text("https://reviewer.test"), TrialProviderModels: []byte(`{"sonnet":{"model":"configured-trial"}}`),
		GradeHarness: "claude", GradeProviderBound: true,
		GradeRequestedModel: pgconv.Text("sonnet"), GradeObservedModel: pgconv.Text("runtime-model"),
		GradeProviderUrl: pgconv.Text("https://reviewer.test"), GradeProviderModels: []byte(`{"sonnet":{"model":"configured-grade"}}`),
	}
	if got := evaluateGradeIdentity(row); got != providers.SameModel {
		t.Fatalf("observed identity: got %v, want SameModel", got)
	}
	row.TrialObservedModel = pgconv.Text("")
	row.TrialProviderModels = []byte(`{"sonnet":{"model":"runtime-model"}}`)
	if got := evaluateGradeIdentity(row); got != providers.Unresolved {
		t.Fatalf("requested-only trial: got %v, want Unresolved", got)
	}
}

func TestGradePanelPendingUntilBothReviewersSettle(t *testing.T) {
	pair := trialGradeResults{lead: evalgrade.Result{Verdict: "unknown"}}
	if got := pair.verdict(true); got != "" {
		t.Fatalf("unfinished panel = %q", got)
	}
	pair.cross = evalgrade.Result{Verdict: "pass"}
	if got := pair.verdict(true); got != "unknown" {
		t.Fatalf("finished panel = %q", got)
	}
}
