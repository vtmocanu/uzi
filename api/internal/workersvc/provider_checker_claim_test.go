package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var codexProviderTrio = []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}

// A Codex provider cross_check checker needs codex_provider_checker_v1 on top of the Codex provider
// trio (PRD #4574 M2); the judge term is unchanged and neither term leaks into the other kind.
func TestWorkerSupportsProviderCodexChecker(t *testing.T) {
	withChecker := append(append([]string{}, codexProviderTrio...), capability.CodexProviderCheckerV1)
	withJudge := append(append([]string{}, codexProviderTrio...), capability.CodexProviderJudgeV1)
	for _, tc := range []struct {
		name string
		caps []string
		kind string
		want bool
	}{
		{"trio without the checker capability, cross_check", codexProviderTrio, runkind.CrossCheck, false},
		{"trio with the checker capability, cross_check", withChecker, runkind.CrossCheck, true},
		{"checker capability alone, cross_check", []string{capability.CodexProviderCheckerV1}, runkind.CrossCheck, false},
		{"trio with only the judge capability, cross_check", withJudge, runkind.CrossCheck, false},
		{"trio without the checker capability, issue", codexProviderTrio, runkind.Issue, true},
		{"trio with only the checker capability, judge", withChecker, runkind.Judge, false},
		{"trio with only the judge capability, judge", withJudge, runkind.Judge, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSupportsProvider(store.Worker{ProtocolCapabilities: tc.caps}, harnessCodex, tc.kind, providerKeyModeUser, false); got != tc.want {
				t.Fatalf("workerSupportsProvider(codex, %s) = %t, want %t", tc.kind, got, tc.want)
			}
		})
	}
}

// A Claude provider cross_check checker needs claude_provider_checker_v1 on top of claude_provider_v1
// (PRD #4322 M2): the checker term gates kind cross_check only, so it leaks into no other kind, and
// neither the judge nor the job capability substitutes for it. Eval grading needs the judge capability,
// not the checker one.
func TestWorkerSupportsProviderClaudeChecker(t *testing.T) {
	base := []string{capability.ClaudeProviderV1}
	withChecker := []string{capability.ClaudeProviderV1, capability.ClaudeProviderCheckerV1}
	withJudgeAndJob := []string{capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1, capability.ClaudeProviderJobV1}
	for _, tc := range []struct {
		name string
		caps []string
		kind string
		want bool
	}{
		{"claude_provider_v1 only, cross_check", base, runkind.CrossCheck, false},
		{"claude_provider_v1 with the checker capability, cross_check", withChecker, runkind.CrossCheck, true},
		{"checker capability alone, cross_check", []string{capability.ClaudeProviderCheckerV1}, runkind.CrossCheck, false},
		{"judge and job capabilities without the checker capability, cross_check", withJudgeAndJob, runkind.CrossCheck, false},
		{"codex checker capability does not stand in, cross_check", []string{capability.ClaudeProviderV1, capability.CodexProviderCheckerV1}, runkind.CrossCheck, false},
		{"claude_provider_v1 only, issue", base, runkind.Issue, true},
		{"claude_provider_v1 with the checker capability, issue", withChecker, runkind.Issue, true},
		{"claude_provider_v1 with the checker capability, judge", withChecker, runkind.Judge, false},
		{"claude_provider_v1 with the checker capability, job", withChecker, runkind.Job, false},
		{"judge capability, judge", []string{capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1}, runkind.Judge, true},
		{"job capability, job", []string{capability.ClaudeProviderV1, capability.ClaudeProviderJobV1}, runkind.Job, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSupportsProvider(store.Worker{ProtocolCapabilities: tc.caps}, harnessClaude, tc.kind, providerKeyModeUser, false); got != tc.want {
				t.Fatalf("workerSupportsProvider(claude, %s) = %t, want %t", tc.kind, got, tc.want)
			}
		})
	}
	// Eval grading needs its own pair and the judge capability: the checker capability is neither
	// required nor sufficient.
	grade := []string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1}
	if workerSupportsProvider(store.Worker{ProtocolCapabilities: append(append([]string{}, grade...), capability.ClaudeProviderCheckerV1)}, harnessClaude, runkind.EvalGrade, providerKeyModeUser, false) {
		t.Error("the Claude checker capability admitted an eval_grade run without the judge capability")
	}
	if !workerSupportsProvider(store.Worker{ProtocolCapabilities: append(append([]string{}, grade...), capability.ClaudeProviderJudgeV1)}, harnessClaude, runkind.EvalGrade, providerKeyModeUser, false) {
		t.Error("the Claude judge capability must admit eval_grade without the checker capability")
	}
}

// assembleClaim claims a provider-bound cross_check checker of either engine once the worker advertises
// that engine's checker capability (PRD #4574 M2 for Codex, PRD #4322 M2 for Claude): refused without it
// (the worker-capability backstop in front of the vault open), and, with it, past every refusal and into
// the claim body, proven by GetRunClaimContext returning the errClaimBodyReached sentinel. A profile-bound
// (isolated) provider checker stays refused on a fully capable lane worker.
func TestAssembleClaimProviderCrossCheckLane(t *testing.T) {
	allCaps := store.Worker{ProtocolCapabilities: append(append([]string{
		capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1, capability.ClaudeProviderJobV1, capability.ClaudeProviderCheckerV1,
	}, codexProviderTrio...), capability.CodexProviderJudgeV1, capability.CodexProviderCheckerV1)}

	claude := providerBoundRow(runkind.CrossCheck)
	// A Claude worker with every Claude capability except the checker one (and no Codex checker capability).
	noClaudeChecker := store.Worker{ProtocolCapabilities: append(append([]string{
		capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1, capability.ClaudeProviderJobV1,
	}, codexProviderTrio...), capability.CodexProviderJudgeV1, capability.CodexProviderCheckerV1)}
	// Every negative case below carries the same sentinel store as its positive control: were its refusal
	// removed, the claim would reach the body and return errClaimBodyReached, a plain assertion failure,
	// instead of panicking on a nil store.
	if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: claude.ID}}).assembleClaim(context.Background(), noClaudeChecker, claude); !errors.Is(err, errProviderLaneClaimRefused) {
		t.Fatalf("claude provider cross_check without the checker capability err = %v, want errProviderLaneClaimRefused", err)
	}
	stubClaude := &claimBodySentinelStore{t: t, want: claude.ID}
	if _, err := (&Service{q: stubClaude}).assembleClaim(context.Background(), allCaps, claude); !errors.Is(err, errClaimBodyReached) {
		t.Fatalf("claude provider cross_check on a capable worker err = %v, want errClaimBodyReached (refused before the claim body?)", err)
	}
	isolated := providerBoundRow(runkind.CrossCheck)
	isolated.EgressProfileID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	laneWorker := allCaps
	laneWorker.IsolatedLane = true
	if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: isolated.ID}}).assembleClaim(context.Background(), laneWorker, isolated); !errors.Is(err, errProviderLaneClaimRefused) {
		t.Fatalf("isolated claude provider cross_check err = %v, want errProviderLaneClaimRefused", err)
	}

	codex := providerBoundRow(runkind.CrossCheck)
	codex.Harness = harnessCodex
	noChecker := store.Worker{ProtocolCapabilities: codexProviderTrio}
	if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: codex.ID}}).assembleClaim(context.Background(), noChecker, codex); !errors.Is(err, errProviderLaneClaimRefused) {
		t.Fatalf("codex provider cross_check without the checker capability err = %v, want errProviderLaneClaimRefused", err)
	}

	stub := &claimBodySentinelStore{t: t, want: codex.ID}
	_, err := (&Service{q: stub}).assembleClaim(context.Background(), allCaps, codex)
	if !errors.Is(err, errClaimBodyReached) {
		t.Fatalf("codex provider cross_check on a capable worker err = %v, want errClaimBodyReached (refused before the claim body?)", err)
	}
}

// errClaimBodyReached is what claimBodySentinelStore.GetRunClaimContext returns. It must not be
// pgx.ErrNoRows: assembleClaim handles that by querying further on the nil embedded Store.
var errClaimBodyReached = errors.New("claim body reached")

// claimBodySentinelStore embeds a nil Store and serves only GetRunClaimContext, the first query
// the claim body issues after every provider-lane refusal.
type claimBodySentinelStore struct {
	Store
	t    *testing.T
	want uuid.UUID
}

func (s *claimBodySentinelStore) GetRunClaimContext(_ context.Context, runID uuid.UUID) (store.GetRunClaimContextRow, error) {
	if runID != s.want {
		s.t.Errorf("GetRunClaimContext(%s), want %s", runID, s.want)
		return store.GetRunClaimContextRow{}, errors.New("unexpected run id")
	}
	return store.GetRunClaimContextRow{}, errClaimBodyReached
}
