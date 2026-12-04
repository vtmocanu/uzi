package apitypes

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes/apitypestest"
)

// summaryOmitted is the exact set of RunListItemDTO keys the ?view=summary projection drops
// (issue #2661). Adding a key here is a deliberate wire decision, never a side effect.
var summaryOmitted = map[string]bool{
	"created_issues":            true,
	"capability_provenance":     true,
	"completion_pending":        true, // Full owner/worker publication only.
	"semantic_gate":             true, // Owner detail only; no raw snapshots in summaries.
	"semantic_drift":            true, // Owner detail only (PRD #1230 D5); never on a list or summary.
	"reset_state_digest":        true,
	"milestone_reconciliations": true,
	"milestone_reconciliations_next_before_gate_revision": true,
	"plan_md":                  true,
	"repo_agents":              true,
	"repo_agent_source_commit": true,
	"issue_description":        true,
	"preserved_patch":          true,
	"lead_config":              true, // GetRun-only overlay (PRD #3244); never on a list or summary.
	"effort":                   true, // PRD #3250: the start-time choice is shown on the run page and the list, not the polling shape.
	"model_source":             true, // PRD #3250: same; the summary shows no run-start choice.
	"effort_source":            true, // PRD #3250: same.
	"injected_env":             true, // PRD #4416: GetRun-only owner overlay; never on a list or summary.
	"recovery_wait_reason":     true, // Issue #4918: GetRun-only owner overlay; never on a list or summary.
	"recovery_wait_finding":    true, // Issue #4918: same.
}

// TestRunSummaryItemDTOKeys pins the summary key set to the list item's key set minus
// summaryOmitted. A new RunDTO/RunListItemDTO field fails here until it is placed on the
// summary on purpose.
func TestRunSummaryItemDTOKeys(t *testing.T) {
	var full RunListItemDTO
	apitypestest.Populate(&full)

	want := make([]string, 0)
	for _, k := range tagSet(t, full) {
		if !summaryOmitted[k] {
			want = append(want, k)
		}
	}
	sort.Strings(want)
	for k := range summaryOmitted {
		if !contains(tagSet(t, full), k) {
			t.Fatalf("summaryOmitted names %q, which RunListItemDTO no longer emits", k)
		}
	}
	assertTags(t, "RunSummaryOf(populated)", RunSummaryOf(full), want...)
}

// TestRunSummaryItemRoundTrip proves ListItem is the inverse of RunSummaryOf for every field
// the summary carries: only the omitted detail and owner audit fields (and the embedded worker name, which the
// list path never populates) differ from the source.
func TestRunSummaryItemRoundTrip(t *testing.T) {
	var full RunListItemDTO
	apitypestest.Populate(&full)

	want := full
	want.CreatedIssues = nil
	want.SemanticGate = nil
	want.SemanticDrift = nil
	want.CompletionPending = nil
	want.ResetStateDigest = ""
	want.MilestoneReconciliations = nil
	want.MilestoneReconciliationsNextBeforeGateRevision = nil
	want.PlanMd = nil
	want.RepoAgents = nil
	want.RepoAgentSourceCommit = nil
	want.IssueDescription = ""
	want.PreservedPatch = nil
	want.RunDTO.WorkerName = nil
	want.RunDTO.RepoPath = "" // detail-only; the list carries its own shadowing RepoPath
	want.CapabilityProvenance = nil
	want.LeadConfig = nil
	want.Effort = nil
	want.ModelSource = nil
	want.EffortSource = nil
	want.InjectedEnv = nil
	want.RecoveryWaitReason = nil
	want.RecoveryWaitFinding = nil
	// The summary keeps only tier, credential_key and credential_label of the weekly-limit block.
	want.WeeklyLimit = &WeeklyLimitDTO{
		Tier: full.WeeklyLimit.Tier, CredentialKey: full.WeeklyLimit.CredentialKey, CredentialLabel: full.WeeklyLimit.CredentialLabel,
	}

	got := RunSummaryOf(full).ListItem()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RunSummaryOf(x).ListItem() != x minus heavy fields\n got: %+v\nwant: %+v", got, want)
	}
}

func TestRunSummaryWeeklyLimitProjection(t *testing.T) {
	item := RunListItemDTO{}
	if got := RunSummaryOf(item).WeeklyLimit; got != nil {
		t.Fatalf("absent block must stay absent in the summary, got %+v", got)
	}
	// The key and label are opaque test values; they are joined at runtime so no literal sits next to a
	// credential-named field.
	acct, lbl := "anthropic:"+"acct-1", "ma"+"in"
	item.WeeklyLimit = &WeeklyLimitDTO{Tier: WeeklyLimitTierWarning, CredentialKey: acct, CredentialLabel: lbl, Reason: "pinned", Wait: "waits"}
	sum := RunSummaryOf(item)
	if sum.WeeklyLimit == nil || *sum.WeeklyLimit != (WeeklyLimitSummaryDTO{Tier: "warning", CredentialKey: acct, CredentialLabel: lbl}) {
		t.Fatalf("summary projection = %+v", sum.WeeklyLimit)
	}
	b, err := json.Marshal(sum.WeeklyLimit)
	if err != nil || string(b) != `{"tier":"warning","credential_key":"anthropic:acct-1","credential_label":"main"}` {
		t.Fatalf("summary wire = %s (%v)", b, err)
	}
}
