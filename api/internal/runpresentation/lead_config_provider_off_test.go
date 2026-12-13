package runpresentation_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runpresentation"
)

// The provider-effort-off configuration marker (issue #5115) renders as its own configured fact, apart
// from the observed evidence, which keeps its wording.
func TestLeadConfigViewProviderEffortOff(t *testing.T) {
	str := func(s string) *string { return &s }
	const note = "This is the lead agent; subagents with their own pin may differ."
	cases := []struct {
		name      string
		harness   string
		row       apitypes.LeadPhaseConfigDTO
		wantChip  string
		wantLines []string
	}{
		{
			name:    "pre-dispatch row without any observation",
			harness: "claude",
			row: apitypes.LeadPhaseConfigDTO{
				Phase: "plan", Harness: "claude", ProviderEffortOff: true,
				RequestedModel: str("opus"), RequestedModelSource: "user_default",
				RequestedEffort: str("high"), RequestedEffortMode: "explicit", RequestedEffortSource: "run_override",
			},
			wantChip: "lead: opus · configured: effort off for this provider model (requested high, this run)",
			wantLines: []string{
				"opus: your Claude default",
				"high: this run",
				"configured: effort off for this provider model (requested high, this run)",
				"runtime: not reported yet",
				"effort: not reported yet",
				note,
			},
		},
		{
			name:    "codex row whose effort the runtime did not report",
			harness: "codex",
			row: apitypes.LeadPhaseConfigDTO{
				Phase: "plan", Harness: "codex", ProviderEffortOff: true,
				RequestedModel: str("gpt-5"), RequestedModelSource: "template",
				RequestedEffortMode: "runtime_default", RequestedEffortSource: "builtin",
				ObservedModel: str("gpt-5"), ObservedModelEvidence: str("codex_thread_response"),
				ObservedEffortEvidence: str("unknown"),
			},
			wantChip: "lead: gpt-5 · configured: effort off for this provider model (requested runtime default)",
			wantLines: []string{
				"gpt-5: lead template",
				"runtime default",
				"configured: effort off for this provider model (requested runtime default)",
				"runtime: gpt-5 (Codex thread config)",
				"effort: not reported by the runtime",
				note,
			},
		},
		{
			name:    "claude row with no effort observed stays its own evidence",
			harness: "claude",
			row: apitypes.LeadPhaseConfigDTO{
				Phase: "plan", Harness: "claude", ProviderEffortOff: true,
				RequestedModel: str("opus"), RequestedModelSource: "template",
				RequestedEffort: str("medium"), RequestedEffortMode: "explicit", RequestedEffortSource: "builtin",
				ObservedModel: str("corp-opus"), ObservedModelEvidence: str("claude_init"),
				ObservedEffortEvidence: str("claude_get_settings"),
			},
			wantChip: "lead: opus · configured: effort off for this provider model (requested medium, built-in)",
			wantLines: []string{
				"opus: lead template",
				"medium: built-in",
				"configured: effort off for this provider model (requested medium, built-in)",
				"runtime: corp-opus (Claude SDK init)",
				"effort: not sent",
				note,
			},
		},
		{
			name:    "an observed level contradicting off stays visible",
			harness: "claude",
			row: apitypes.LeadPhaseConfigDTO{
				Phase: "plan", Harness: "claude", ProviderEffortOff: true,
				RequestedModel: str("opus"), RequestedModelSource: "user_default",
				RequestedEffort: str("high"), RequestedEffortMode: "explicit", RequestedEffortSource: "run_override",
				ObservedModel: str("corp-opus"), ObservedModelEvidence: str("claude_init"),
				ObservedEffort: str("high"), ObservedEffortEvidence: str("claude_init"),
			},
			wantChip: "lead: opus · configured: effort off for this provider model (requested high, this run); observed high",
			wantLines: []string{
				"opus: your Claude default",
				"high: this run",
				"configured: effort off for this provider model (requested high, this run)",
				"runtime: corp-opus (Claude SDK init)",
				"effort: high (Claude SDK init)",
				note,
			},
		},
		{
			name:    "a row without the marker is unchanged",
			harness: "claude",
			row: apitypes.LeadPhaseConfigDTO{
				Phase: "plan", Harness: "claude",
				RequestedModel: str("opus"), RequestedModelSource: "user_default",
				RequestedEffort: str("high"), RequestedEffortMode: "explicit", RequestedEffortSource: "run_override",
				ObservedModel: str("claude-opus-4"), ObservedModelEvidence: str("claude_init"),
				ObservedEffort: str("high"), ObservedEffortEvidence: str("claude_init"),
			},
			wantChip: "lead: opus · high",
			wantLines: []string{
				"opus: your Claude default",
				"high: this run",
				"runtime: claude-opus-4 (Claude SDK init)",
				"effort: high (Claude SDK init)",
				note,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := runpresentation.LeadConfigView(runpresentation.LeadConfigViewInput{
				Status: "running", Harness: c.harness,
				LeadConfig: &apitypes.RunLeadConfigDTO{Applicable: true, ClaimGeneration: 1, Current: true, Phases: []apitypes.LeadPhaseConfigDTO{c.row}},
			})
			if got.Chip != c.wantChip {
				t.Errorf("chip = %q, want %q", got.Chip, c.wantChip)
			}
			if !reflect.DeepEqual(got.Lines, c.wantLines) {
				t.Errorf("lines = %q, want %q", got.Lines, c.wantLines)
			}
			if all := got.Chip + strings.Join(got.Lines, "\n"); strings.Contains(all, "none sent") {
				t.Errorf("rendering says none sent: %q", all)
			}
		})
	}
}
