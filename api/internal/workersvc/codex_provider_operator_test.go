package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #5028 D4: a Codex run bound to an organization-funded key (mode operator_key) needs
// codex_provider_operator_v1 on every lane, and only a Codex run does. Workers of v0.87.0-rc.29 to rc.33
// advertise the rest of the Codex provider set (including the judge and checker capabilities) but predate
// the provider-key screening of issue #4947, so they must never receive an organization key.

// codexRC29to33Caps is the Codex capability set of those workers: every Codex provider capability and
// none of the operator one.
var codexRC29to33Caps = []string{
	capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4,
	capability.CodexProviderJudgeV1, capability.CodexProviderCheckerV1,
}

func withOperatorCap(caps []string) []string {
	return append(append([]string{}, caps...), capability.CodexProviderOperatorV1)
}

func TestWorkerSupportsProviderCodexOperator(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caps   []string
		engine string
		kind   string
		mode   string
		want   bool
	}{
		// The term: a Codex operator_key run needs the capability on every lane.
		{"codex operator issue, old set", codexRC29to33Caps, harnessCodex, runkind.Issue, providerKeyModeOperator, false},
		{"codex operator issue, upgraded set", withOperatorCap(codexRC29to33Caps), harnessCodex, runkind.Issue, providerKeyModeOperator, true},
		{"codex operator judge, old set", codexRC29to33Caps, harnessCodex, runkind.Judge, providerKeyModeOperator, false},
		{"codex operator judge, upgraded set", withOperatorCap(codexRC29to33Caps), harnessCodex, runkind.Judge, providerKeyModeOperator, true},
		{"codex operator cross_check, old set", codexRC29to33Caps, harnessCodex, runkind.CrossCheck, providerKeyModeOperator, false},
		{"codex operator cross_check, upgraded set", withOperatorCap(codexRC29to33Caps), harnessCodex, runkind.CrossCheck, providerKeyModeOperator, true},
		// The capability refines the Codex provider set; it never replaces a member of it.
		{"operator capability alone", []string{capability.CodexProviderOperatorV1}, harnessCodex, runkind.Issue, providerKeyModeOperator, false},
		{"operator capability without codex_provider_v1", []string{capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderOperatorV1}, harnessCodex, runkind.Issue, providerKeyModeOperator, false},
		{"operator capability without the judge capability, judge", []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderOperatorV1}, harnessCodex, runkind.Judge, providerKeyModeOperator, false},
		{"operator capability without the checker capability, cross_check", []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderOperatorV1}, harnessCodex, runkind.CrossCheck, providerKeyModeOperator, false},
		// A Codex user_key run (and a caller with no frozen mode) keeps today's predicate.
		{"codex user_key issue, old set", codexRC29to33Caps, harnessCodex, runkind.Issue, providerKeyModeUser, true},
		{"codex user_key judge, old set", codexRC29to33Caps, harnessCodex, runkind.Judge, providerKeyModeUser, true},
		{"codex user_key cross_check, old set", codexRC29to33Caps, harnessCodex, runkind.CrossCheck, providerKeyModeUser, true},
		{"codex with no mode, old set", codexRC29to33Caps, harnessCodex, runkind.Issue, "", true},
		{"codex with an unknown mode, old set", codexRC29to33Caps, harnessCodex, runkind.Issue, "bogus_mode", true},
		// A Claude run ignores the mode: its organization-funded runs stay eligible without the capability.
		{"claude operator issue, claude_provider_v1 only", []string{capability.ClaudeProviderV1}, harnessClaude, runkind.Issue, providerKeyModeOperator, true},
		{"claude operator judge", []string{capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1}, harnessClaude, runkind.Judge, providerKeyModeOperator, true},
		{"claude operator cross_check", []string{capability.ClaudeProviderV1, capability.ClaudeProviderCheckerV1}, harnessClaude, runkind.CrossCheck, providerKeyModeOperator, true},
		{"claude operator issue, the Codex operator capability alone", []string{capability.CodexProviderOperatorV1}, harnessClaude, runkind.Issue, providerKeyModeOperator, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSupportsProvider(store.Worker{ProtocolCapabilities: tc.caps}, tc.engine, tc.kind, tc.mode, false); got != tc.want {
				t.Fatalf("workerSupportsProvider(%s, %s, mode=%q) = %t, want %t", tc.engine, tc.kind, tc.mode, got, tc.want)
			}
		})
	}
}

// A caller holding the run row gets the engine, the kind and the frozen mode from it, so none can forget
// the mode.
func TestWorkerSupportsRunProviderReadsTheModeFromTheRun(t *testing.T) {
	old := store.Worker{ProtocolCapabilities: codexRC29to33Caps}
	upgraded := store.Worker{ProtocolCapabilities: withOperatorCap(codexRC29to33Caps)}
	for _, tc := range []struct {
		name   string
		mode   pgtype.Text
		worker store.Worker
		want   bool
	}{
		{"operator_key, old worker", pgtype.Text{String: providerKeyModeOperator, Valid: true}, old, false},
		{"operator_key, upgraded worker", pgtype.Text{String: providerKeyModeOperator, Valid: true}, upgraded, true},
		{"user_key, old worker", pgtype.Text{String: providerKeyModeUser, Valid: true}, old, true},
		{"unset mode, old worker", pgtype.Text{}, old, true},
		{"an operator_key string on an unset (invalid) column is not read", pgtype.Text{String: providerKeyModeOperator}, old, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := providerBoundRow(runkind.Issue)
			run.Harness = harnessCodex
			run.ModelProviderKeyMode = tc.mode
			if got := workerSupportsRunProvider(tc.worker, run, false); got != tc.want {
				t.Fatalf("workerSupportsRunProvider = %t, want %t", got, tc.want)
			}
		})
	}
	// The kind comes from the run too: the judge capability is part of the same conjunction.
	judge := providerBoundRow(runkind.Judge)
	judge.Harness = harnessCodex
	judge.ModelProviderKeyMode = pgtype.Text{String: providerKeyModeOperator, Valid: true}
	noJudge := store.Worker{ProtocolCapabilities: []string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderOperatorV1}}
	if workerSupportsRunProvider(noJudge, judge, false) {
		t.Error("an operator-capable worker without the judge capability was admitted for an operator_key judge")
	}
}

func codexOperatorRunRow(kind, harness string) store.Run {
	run := providerBoundRow(kind)
	run.Harness = harness
	run.ModelProviderKeyMode = pgtype.Text{String: providerKeyModeOperator, Valid: true}
	return run
}

// The production entry point (assembleClaim) refuses an operator_key Codex run on every lane before any
// read when the claiming worker is an rc.29 to rc.33 worker, and goes past the lane gate with the
// capability. The sentinel store panics on any read but GetRunClaimContext, the first query the run lane's
// body issues after every provider-lane refusal.
func TestAssembleClaimCodexOperatorWorkerFloor(t *testing.T) {
	old := store.Worker{ProtocolCapabilities: codexRC29to33Caps}
	upgraded := store.Worker{ProtocolCapabilities: withOperatorCap(codexRC29to33Caps)}
	for _, kind := range []string{runkind.Issue, runkind.Judge, runkind.CrossCheck} {
		t.Run(kind, func(t *testing.T) {
			run := codexOperatorRunRow(kind, harnessCodex)
			if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: run.ID}}).assembleClaim(context.Background(), old, run); !errors.Is(err, errProviderLaneClaimRefused) {
				t.Fatalf("operator_key Codex %s on the rc.29 to rc.33 set err = %v, want errProviderLaneClaimRefused", kind, err)
			}
			_, err := (&Service{q: &claimBodySentinelStore{t: t, want: run.ID}}).assembleClaim(context.Background(), upgraded, run)
			if errors.Is(err, errProviderLaneClaimRefused) {
				t.Fatalf("operator_key Codex %s with codex_provider_operator_v1 was refused by the lane gate: %v", kind, err)
			}
			switch kind {
			case runkind.Judge:
				// The judge lane assembles its binding before the claim body: with the capability it reaches the
				// organization-key arm (PRD #5028 M2 admits a Codex operator_key shape). The sentinel store models
				// no organization reads, so the arm fails closed on its reader check before any read.
				if !errors.Is(err, errCredentialUnavailable) || !strings.Contains(err.Error(), "organization provider bindings") {
					t.Fatalf("operator_key Codex judge with the capability err = %v, want the organization-key arm (credential unavailable)", err)
				}
			default:
				if !errors.Is(err, errClaimBodyReached) {
					t.Fatalf("operator_key Codex %s with the capability err = %v, want errClaimBodyReached", kind, err)
				}
			}
		})
	}
	// Controls: a Codex user_key run of the same kinds and a Claude operator_key run need no new capability.
	for _, kind := range []string{runkind.Issue, runkind.CrossCheck} {
		run := providerBoundRow(kind)
		run.Harness = harnessCodex
		if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: run.ID}}).assembleClaim(context.Background(), old, run); !errors.Is(err, errClaimBodyReached) {
			t.Fatalf("user_key Codex %s on the rc.29 to rc.33 set err = %v, want errClaimBodyReached", kind, err)
		}
	}
	claude := codexOperatorRunRow(runkind.Issue, harnessClaude)
	claudeOnly := store.Worker{ProtocolCapabilities: []string{capability.ClaudeProviderV1}}
	if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: claude.ID}}).assembleClaim(context.Background(), claudeOnly, claude); !errors.Is(err, errClaimBodyReached) {
		t.Fatalf("operator_key Claude issue on a worker without the Codex capability err = %v, want errClaimBodyReached", err)
	}
	// The capability alone admits nothing: no Codex provider set, no Claude provider capability.
	operatorOnly := store.Worker{ProtocolCapabilities: []string{capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexProviderOperatorV1}}
	for _, run := range []store.Run{providerBoundRowOn(harnessCodex), codexOperatorRunRow(runkind.Issue, harnessClaude)} {
		if _, err := (&Service{q: &claimBodySentinelStore{t: t, want: run.ID}}).assembleClaim(context.Background(), operatorOnly, run); !errors.Is(err, errProviderLaneClaimRefused) {
			t.Fatalf("%s run on a worker with only the operator capability err = %v, want errProviderLaneClaimRefused", run.Harness, err)
		}
	}
}

// providerBoundRowOn is a Codex or Claude user_key issue run.
func providerBoundRowOn(harness string) store.Run {
	run := providerBoundRow(runkind.Issue)
	run.Harness = harness
	return run
}

// assembleProviderBinding carries its own worker-capability backstop (the issue run's claim body and the
// wake path both reach it), checked before any binding read, so it is pinned independently of
// assembleClaim: the old set is refused with the lane refusal and nothing is read; with the capability the
// binding dispatch runs and the Codex organization key reaches the organization-key arm (PRD #5028 M2), which
// this fake store, modelling no organization reads, fails closed on before any read.
func TestAssembleProviderBindingCodexOperatorWorkerFloor(t *testing.T) {
	run := codexOperatorRunRow(runkind.Issue, harnessCodex)
	fs := &fakeStore{}
	ms := &modeFenceStore{fakeStore: fs}
	svc := New(ms, newBox(t), testParams())
	svc.p.ProviderAllowedBaseURLs = []string{pvBase}

	_, err := svc.assembleProviderBinding(context.Background(), store.Worker{ProtocolCapabilities: codexRC29to33Caps}, run)
	if !errors.Is(err, errProviderLaneClaimRefused) {
		t.Fatalf("old worker err = %v, want errProviderLaneClaimRefused", err)
	}
	if ms.revisionLookups != 0 || ms.keyLookups != 0 || len(fs.byIDLookups) != 0 {
		t.Fatalf("a refused lane read the store: revision=%d key=%d keyOpens=%d, want all 0", ms.revisionLookups, ms.keyLookups, len(fs.byIDLookups))
	}

	_, err = svc.assembleProviderBinding(context.Background(), store.Worker{ProtocolCapabilities: withOperatorCap(codexRC29to33Caps)}, run)
	if errors.Is(err, errProviderLaneClaimRefused) {
		t.Fatalf("upgraded worker was refused by the capability backstop: %v", err)
	}
	if !errors.Is(err, errCredentialUnavailable) || !strings.Contains(err.Error(), "organization provider bindings") {
		t.Fatalf("upgraded worker err = %v, want the organization-key arm (credential unavailable on a store without organization reads)", err)
	}
	if ms.revisionLookups != 0 || ms.keyLookups != 0 || len(fs.byIDLookups) != 0 {
		t.Fatalf("the organization-key arm read the per-user tables: revision=%d key=%d keyOpens=%d, want all 0", ms.revisionLookups, ms.keyLookups, len(fs.byIDLookups))
	}

	// Control: a Codex user_key binding on the old set passes the backstop (it then reaches the user-key arm).
	user := providerBoundRowOn(harnessCodex)
	if _, err := svc.assembleProviderBinding(context.Background(), store.Worker{ProtocolCapabilities: codexRC29to33Caps}, user); errors.Is(err, errProviderLaneClaimRefused) {
		t.Fatalf("a Codex user_key binding on the old set was refused by the capability backstop: %v", err)
	}
}

// codexOperatorHealthStore answers the provider count by the frozen mode the call carries ("" when the
// mode is unset, which is the re-count that drops only the operator requirement) and records the calls.
type codexOperatorHealthStore struct {
	*healthFakeStore
	counts map[string]int64
	errs   map[string]error
	calls  []store.CountOnlineWorkersSatisfyingProviderParams
}

func (f *codexOperatorHealthStore) CountOnlineWorkersSatisfyingProvider(_ context.Context, arg store.CountOnlineWorkersSatisfyingProviderParams) (int64, error) {
	f.calls = append(f.calls, arg)
	mode := arg.ModelProviderKeyMode.String
	return f.counts[mode], f.errs[mode]
}
func (f *codexOperatorHealthStore) CountOnlineWorkersSatisfyingCodexHarness(context.Context, uuid.UUID) (int64, error) {
	return 1, nil
}
func (f *codexOperatorHealthStore) CountOnlineWorkersSatisfyingCodexRuntime(context.Context, uuid.UUID) (int64, error) {
	return 1, nil
}

// The health reason of a queued organization-funded Codex run names the one missing capability when the
// owner's fleet satisfies everything else (the re-count with the mode unset finds a worker), on every
// lane, and keeps today's reason when more than that is missing, when the re-count fails, and for the runs
// the term does not touch.
func TestHealthCodexOperatorCapabilityReason(t *testing.T) {
	genericFor := func(kind string) string {
		if kind == runkind.Judge {
			return reasonNoCodexProviderJudgeCapableWorker
		}
		return reasonNoProviderCapableWorker
	}
	for _, kind := range []string{runkind.Issue, runkind.Judge, runkind.CrossCheck} {
		run := func(mode string) store.ListActiveRunsForHealthRow {
			r := queuedRunPastThreshold()
			r.Harness = harnessCodex
			r.Kind = kind
			r.RepoID = pgtype.UUID{}
			r.ModelProviderKeyMode = pgtype.Text{String: mode, Valid: mode != ""}
			return r
		}
		for _, tc := range []struct {
			name      string
			mode      string
			counts    map[string]int64
			errs      map[string]error
			want      string
			wantCalls []string // the ModelProviderKeyMode of each count call ("" is unset)
		}{
			{"only the operator capability is missing", providerKeyModeOperator, map[string]int64{providerKeyModeOperator: 0, "": 1}, nil,
				reasonNoCodexProviderOperatorCapableWorker, []string{providerKeyModeOperator, ""}},
			{"more than the operator capability is missing", providerKeyModeOperator, map[string]int64{providerKeyModeOperator: 0, "": 0}, nil,
				genericFor(kind), []string{providerKeyModeOperator, ""}},
			{"the re-count fails", providerKeyModeOperator, map[string]int64{providerKeyModeOperator: 0, "": 1}, map[string]error{"": errors.New("count failed")},
				genericFor(kind), []string{providerKeyModeOperator, ""}},
			{"a capable worker exists", providerKeyModeOperator, map[string]int64{providerKeyModeOperator: 1, "": 1}, nil,
				reasonWaitingWorker, []string{providerKeyModeOperator}},
			{"a user_key run is not re-counted", providerKeyModeUser, map[string]int64{providerKeyModeUser: 0, "": 1}, nil,
				genericFor(kind), []string{providerKeyModeUser}},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				if kind == runkind.CrossCheck && tc.want == reasonWaitingWorker {
					// A cross_check run's later rungs read per-child eligibility, which this fake store does
					// not model (see TestHealthProviderCheckerGenericReason).
					t.Skip("the later cross-check rungs are not modelled by the fake store")
				}
				fs := &codexOperatorHealthStore{healthFakeStore: &healthFakeStore{onlineWorkers: 1, freeSlotWorkers: 1}, counts: tc.counts, errs: tc.errs}
				svc := healthSvc(fs, defaultHealthSettings())
				r := run(tc.mode)
				if got := svc.queuedReason(context.Background(), t0, r, thWithLimit(testCustodyLimit)); got != tc.want {
					t.Fatalf("reason=%q want=%q", got, tc.want)
				}
				var gotCalls []string
				for _, c := range fs.calls {
					if c.Engine != harnessCodex || c.Kind != kind || c.UserID != r.UserID {
						t.Fatalf("count call %+v, want engine codex, kind %s, the run's owner", c, kind)
					}
					gotCalls = append(gotCalls, c.ModelProviderKeyMode.String)
				}
				if len(gotCalls) != len(tc.wantCalls) {
					t.Fatalf("count calls = %q, want %q", gotCalls, tc.wantCalls)
				}
				for i := range gotCalls {
					if gotCalls[i] != tc.wantCalls[i] {
						t.Fatalf("count calls = %q, want %q", gotCalls, tc.wantCalls)
					}
				}
			})
		}
	}
	// A Claude organization-funded run is never re-counted and keeps its reason.
	t.Run("claude operator_key keeps the generic reason", func(t *testing.T) {
		r := queuedRunPastThreshold()
		r.Harness = harnessClaude
		r.Kind = runkind.Issue
		r.RepoID = pgtype.UUID{}
		r.ModelProviderKeyMode = pgtype.Text{String: providerKeyModeOperator, Valid: true}
		fs := &codexOperatorHealthStore{healthFakeStore: &healthFakeStore{onlineWorkers: 1, freeSlotWorkers: 1}, counts: map[string]int64{}}
		svc := healthSvc(fs, defaultHealthSettings())
		if got := svc.queuedReason(context.Background(), t0, r, thWithLimit(testCustodyLimit)); got != reasonNoProviderCapableWorker {
			t.Fatalf("reason=%q want=%q", got, reasonNoProviderCapableWorker)
		}
		if len(fs.calls) != 1 {
			t.Fatalf("count calls = %d, want 1 (no re-count for a Claude run)", len(fs.calls))
		}
	})
}
