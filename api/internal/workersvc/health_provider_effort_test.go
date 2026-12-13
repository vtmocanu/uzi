package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// effortHealthStore answers the provider count by whether the call names the run's provider revision
// (ModelProviderID set: the count with the effort term) or not (the re-count that drops only that term), and
// records the calls.
type effortHealthStore struct {
	*healthFakeStore
	withRevision, withoutRevision int64
	withoutErr                    error
	calls                         []store.CountOnlineWorkersSatisfyingProviderParams
}

func (f *effortHealthStore) CountOnlineWorkersSatisfyingProvider(_ context.Context, arg store.CountOnlineWorkersSatisfyingProviderParams) (int64, error) {
	f.calls = append(f.calls, arg)
	if arg.ModelProviderID.Valid {
		return f.withRevision, nil
	}
	return f.withoutRevision, f.withoutErr
}
func (f *effortHealthStore) CountOnlineWorkersSatisfyingCodexHarness(context.Context, uuid.UUID) (int64, error) {
	return 1, nil
}
func (f *effortHealthStore) CountOnlineWorkersSatisfyingCodexRuntime(context.Context, uuid.UUID) (int64, error) {
	return 1, nil
}

// Issue #5115 D5: a queued provider-bound run whose owner has online provider-capable workers, none of which
// admits the pinned revision's per-model effort keys, names that one missing capability, ahead of the operator,
// judge, job and generic reasons; a fleet missing more keeps today's reason, and a run with no pinned revision
// never asks the second question.
func TestHealthProviderEffortCapabilityReason(t *testing.T) {
	provider := uuid.New()
	for _, lane := range []struct {
		name, engine, kind, mode, generic string
	}{
		{"claude issue", harnessClaude, runkind.Issue, "user_key", reasonNoProviderCapableWorker},
		{"claude judge", harnessClaude, runkind.Judge, "user_key", reasonNoProviderJudgeCapableWorker},
		{"codex issue", harnessCodex, runkind.Issue, "user_key", reasonNoProviderCapableWorker},
		{"codex operator issue", harnessCodex, runkind.Issue, providerKeyModeOperator, reasonNoProviderCapableWorker},
		{"claude job", harnessClaude, runkind.Job, "user_key", reasonNoProviderJobCapableWorker},
	} {
		for _, tc := range []struct {
			name            string
			pinned          bool
			with, without   int64
			withoutErr      error
			want            string
			wantCalls       int
			wantRecountBare bool
			// operatorExtra: an organization-funded Codex run that falls through to today's reasons also asks the
			// operator re-count (mode unset), one more call.
			operatorExtra bool
		}{
			{"only the effort capability is missing", true, 0, 1, nil, reasonNoProviderEffortCapableWorker, 2, true, false},
			{"more than the effort capability is missing", true, 0, 0, nil, lane.generic, 2, true, true},
			{"the re-count fails", true, 0, 1, errors.New("count failed"), lane.generic, 2, true, true},
			{"a capable worker exists", true, 1, 1, nil, reasonWaitingWorker, 1, false, false},
			{"no pinned revision is never re-counted", false, 0, 0, nil, lane.generic, 1, false, true},
		} {
			t.Run(lane.name+"/"+tc.name, func(t *testing.T) {
				if lane.kind == runkind.Job && tc.want == reasonWaitingWorker {
					t.Skip("the job-runner rung after the provider rung is not modelled by the fake store")
				}
				r := queuedRunPastThreshold()
				r.Harness = lane.engine
				r.Kind = lane.kind
				r.RepoID = pgtype.UUID{}
				r.ModelProviderKeyMode = pgtype.Text{String: lane.mode, Valid: true}
				if tc.pinned {
					r.ModelProviderID = pgtype.UUID{Bytes: provider, Valid: true}
					r.ModelProviderRevision = pgtype.Int4{Int32: 3, Valid: true}
				}
				fs := &effortHealthStore{healthFakeStore: &healthFakeStore{onlineWorkers: 1, freeSlotWorkers: 1}, withRevision: tc.with, withoutRevision: tc.without, withoutErr: tc.withoutErr}
				svc := healthSvc(fs, defaultHealthSettings())
				if got := svc.queuedReason(context.Background(), t0, r, thWithLimit(testCustodyLimit)); got != tc.want {
					t.Fatalf("reason=%q want=%q", got, tc.want)
				}
				if len(fs.calls) < 1 {
					t.Fatal("the provider count was not asked")
				}
				// The first count carries the run's pinned revision; the re-count carries neither id nor revision
				// but keeps the key mode, so it drops only the effort term.
				first := fs.calls[0]
				if first.ModelProviderID != r.ModelProviderID || first.ModelProviderRevision != r.ModelProviderRevision {
					t.Fatalf("first count names provider %v revision %v, want the run's %v %v", first.ModelProviderID, first.ModelProviderRevision, r.ModelProviderID, r.ModelProviderRevision)
				}
				wantCalls := tc.wantCalls
				if tc.operatorExtra && lane.engine == harnessCodex && lane.mode == providerKeyModeOperator {
					wantCalls++
				}
				if len(fs.calls) != wantCalls {
					t.Fatalf("count calls = %d, want %d", len(fs.calls), wantCalls)
				}
				if tc.wantRecountBare {
					bare := fs.calls[1]
					if bare.ModelProviderID.Valid || bare.ModelProviderRevision.Valid || bare.ModelProviderKeyMode != r.ModelProviderKeyMode || bare.Engine != lane.engine || bare.Kind != lane.kind {
						t.Fatalf("re-count %+v must drop only the provider revision of %+v", bare, first)
					}
				}
			})
		}
	}
}
