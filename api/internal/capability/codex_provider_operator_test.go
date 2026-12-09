package capability

import (
	"reflect"
	"testing"
)

// PRD #5028 D4: codex_provider_operator_v1 is a protocol capability only. It survives FilterProtocol
// (which drops unknown names, so the API would otherwise strip what a worker advertises), sits
// directly after codex_provider_checker_v1 in the wire order, and never leaks into the scheduler or
// self-reportable vocabularies.
func TestCodexProviderOperatorProtocolVocabulary(t *testing.T) {
	if CodexProviderOperatorV1 != "codex_provider_operator_v1" {
		t.Fatal("wire name drift")
	}
	got := FilterProtocol([]string{CodexProviderOperatorV1, CodexProviderCheckerV1, CodexProviderJudgeV1, CodexProviderOperatorV1, "unknown"})
	if !reflect.DeepEqual(got, []string{CodexProviderJudgeV1, CodexProviderCheckerV1, CodexProviderOperatorV1}) {
		t.Fatalf("protocol order = %v", got)
	}
	if len(Filter([]string{CodexProviderOperatorV1})) != 0 || len(SelfReportable([]string{CodexProviderOperatorV1})) != 0 {
		t.Fatal("operator protocol leaked into scheduler vocabulary")
	}
}
