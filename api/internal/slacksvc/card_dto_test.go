package slacksvc

import (
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

func fullDTO() apitypes.RunDTO {
	at := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	first := at.Add(-time.Hour)
	dl := at.Add(time.Hour)
	tail := &apitypes.UsageTailDTO{InputTokens: 999}
	return apitypes.RunDTO{
		Harness:              "claude",
		QueueReason:          sp("maintenance"),
		Milestones:           []apitypes.Milestone{{ID: "M1", Title: "one"}, {ID: "M2", Title: "two"}, {ID: "M3", Title: "three"}},
		MilestonesCompleted:  []string{"M1"},
		MilestonesInProgress: []string{"M2"},
		Progress: &apitypes.RunProgress{
			State: "percent", Pct: ip(33), MilestoneDone: 1, MilestoneTotal: 3,
			ActiveMilestoneID: "M2", Phase: "implement",
			NowNote: &apitypes.ProgressNote{Text: "wiring it", At: at},
		},
		CurrentActivity: &apitypes.RunActivity{Agent: "coder", AgentLabel: "do it", Tool: "Edit", Detail: "a.go", At: at},
		FirstStartedAt:  &first, DeadlineAt: &dl,
		BudgetUsedSeconds: ip(60), BudgetTotalSeconds: ip(600),
		Usage:              &apitypes.UsageDTO{InputTokens: 10, CacheReadTokens: 20, CacheCreationTokens: 30, OutputTokens: 5, CostUSD: 1.5, CostStatus: "metered"},
		UsageEstimatedTail: tail,
	}
}

func TestProjectCardDTOFields(t *testing.T) {
	d := fullDTO()
	v := ProjectCardDTO(d)
	if v.Progress == nil || v.Progress.State != "percent" {
		t.Fatalf("progress state: %+v", v.Progress)
	}
	if v.Progress.Pct == nil || *v.Progress.Pct != 33 {
		t.Errorf("pct")
	}
	if v.Progress.MilestoneDone != 1 || v.Progress.MilestoneTotal != 3 {
		t.Errorf("milestone counts")
	}
	if v.Progress.ActiveMilestoneTitle != "two" {
		t.Errorf("active title %q", v.Progress.ActiveMilestoneTitle)
	}
	if v.Progress.Phase != "implement" {
		t.Errorf("phase")
	}
	if v.Progress.NowNote != "wiring it" {
		t.Errorf("now note")
	}
	if v.Activity == nil || v.Activity.Agent != "coder" || v.Activity.AgentLabel != "do it" || v.Activity.Tool != "Edit" || v.Activity.Detail != "a.go" || !v.Activity.At.Equal(d.CurrentActivity.At) {
		t.Errorf("activity %+v", v.Activity)
	}
	if v.Timing.FirstStartedAt != d.FirstStartedAt || v.Timing.DeadlineAt != d.DeadlineAt {
		t.Errorf("timing times")
	}
	if *v.Timing.BudgetUsedSeconds != 60 || *v.Timing.BudgetTotalSeconds != 600 {
		t.Errorf("budget")
	}
	if v.Engine.Harness != "claude" || v.Engine.Model != "" {
		t.Errorf("engine %+v", v.Engine)
	}
	if v.Usage == nil || v.Usage.TotalInput != 60 || v.Usage.Output != 5 || v.Usage.CostUSD != 1.5 || v.Usage.CostStatus != "metered" {
		t.Errorf("usage %+v", v.Usage)
	}
	if v.QueueReason != "maintenance" {
		t.Errorf("queue reason")
	}
	if len(v.Milestones.IDs) != 3 || v.Milestones.Titles["M3"] != "three" {
		t.Errorf("milestone ids/titles")
	}
	if !v.Milestones.Completed["M1"] || v.Milestones.Completed["M2"] {
		t.Errorf("completed set")
	}
	if !v.Milestones.InProgress["M2"] || v.Milestones.InProgress["M1"] {
		t.Errorf("in-progress set")
	}
}

func TestProjectCardDTOPctOnlyForPercent(t *testing.T) {
	d := fullDTO()
	d.Progress.State = "stalled"
	if v := ProjectCardDTO(d); v.Progress.Pct != nil {
		t.Errorf("pct must be absent for state stalled")
	}
}

func TestProjectCardDTOAbsentData(t *testing.T) {
	v := ProjectCardDTO(apitypes.RunDTO{Harness: "codex"})
	if v.Progress != nil || v.Activity != nil || v.Usage != nil {
		t.Errorf("absent segments must be nil: %+v", v)
	}
	if v.Engine.Harness != "codex" || v.Engine.Model != "" {
		t.Errorf("engine %+v", v.Engine)
	}
}

func leadPhase(phase string, requested, observed *string) apitypes.LeadPhaseConfigDTO {
	return apitypes.LeadPhaseConfigDTO{Phase: phase, RequestedModel: requested, ObservedModel: observed}
}

func TestProjectCardDTOModelPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		lc         *apitypes.RunLeadConfigDTO
		model      string
		configured bool
	}{
		{"observed wins", &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("implement", sp("req"), sp("obs"))}}, "obs", false},
		{"configured", &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("implement", sp("req"), nil)}}, "req", true},
		{"harness only", &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("implement", nil, nil)}}, "", false},
		{"non-current ignored", &apitypes.RunLeadConfigDTO{Current: false, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("implement", sp("req"), sp("obs"))}}, "", false},
		{"implement over plan", &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("plan", nil, sp("planmodel")), leadPhase("implement", nil, sp("implmodel"))}}, "implmodel", false},
		{"plan when no implement", &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("plan", nil, sp("planmodel"))}}, "planmodel", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := apitypes.RunDTO{Harness: "claude", LeadConfig: c.lc}
			e := ProjectCardDTO(d).Engine
			if e.Harness != "claude" || e.Model != c.model || e.ModelConfigured != c.configured {
				t.Errorf("engine %+v", e)
			}
		})
	}
}
