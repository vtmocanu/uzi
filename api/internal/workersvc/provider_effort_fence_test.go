package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5: errProviderEffortCapabilityMissing is settled by each lane its own existing way. These unit
// tests pin the three mappings over fakes; the finishers' final-delivery fence (the locked worker row, the
// refusal before commit) is pinned over a real transaction in provider_effort_fence_livedb_test.go.

// The run lanes list it among the transient assembly errors: the exact claim goes back to queued (never
// pool_wait, never failed) through the fenced requeue.
func TestFinishRunClaimRequeuesProviderEffortCapabilityMissing(t *testing.T) {
	fs, svc, run, id := finishFixture(t)
	got, err := svc.finishRunClaim(context.Background(), run, nil, errProviderEffortCapabilityMissing, id)
	if got != nil || err != nil {
		t.Fatalf("finishRunClaim = (%v, %v), want idle", got, err)
	}
	if fs.claimRequeued == nil || fs.claimRequeued.PoolWait || fs.claimRequeued.ID != run.ID ||
		fs.claimRequeued.ClaimGeneration != run.ClaimGeneration || fs.claimRequeued.WorkerID != pgconv.UUID(id.workerID) {
		t.Fatalf("requeue = %+v, want the exact claim requeued (pool_wait=false)", fs.claimRequeued)
	}
	if fs.claimFailed != nil || fs.markedFailed != nil || fs.requeuedRun != nil || fs.claimCredParked != nil {
		t.Fatal("the refusal failed or parked the run, or used an unfenced writer")
	}
}

// The eval grade lane cannot requeue (readGradePayload admits only claim generation 1), so the assembly
// refusal reaches assembleGradeClaim as ErrProviderLaneUnsupported, which it settles as reviewer_unavailable.
func TestGradeProviderBindingMapsEffortCapabilityMissingToLaneUnsupported(t *testing.T) {
	run := providerBoundRow(runkind.EvalGrade)
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	keyID := uuid.UUID(run.ModelProviderKeySecretID.Bytes)
	pin, err := json.Marshal(map[string]any{"provider_key_secret_id": keyID, "provider_key_rev": 1, "provider_key_mode": providerKeyModeUser})
	if err != nil {
		t.Fatal(err)
	}
	f := &providerClaimMatrixStore{
		fakeStore: &fakeStore{},
		rev: store.GetModelProviderRevisionForOwnerRow{ProviderID: pid, Revision: 1, Engine: providers.EngineClaude, Protocol: providers.ProtocolAnth,
			AuthStyle: "bearer", BaseUrl: pvBase, ModelMap: []byte(`{"haiku":{"model":"gw-h","effort":"high"}}`)},
		key: store.GetProviderBindingKeyByIDRow{Kind: providerKeyKind(providers.EngineClaude), ProviderID: run.ModelProviderID, EnablementRev: 1},
	}
	svc := New(f, newBox(t), testParams())
	svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	gradeCaps := []string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1, capability.ClaudeProviderJudgeV1}
	row := store.GetClaimedEvalGradeRow{GradeConfig: pin}

	_, err = svc.gradeProviderBinding(context.Background(), store.Worker{ProtocolCapabilities: gradeCaps}, run, row)
	if !errors.Is(err, ErrProviderLaneUnsupported) {
		t.Fatalf("worker without %s: err = %v, want ErrProviderLaneUnsupported", capability.ProviderModelEffortV1, err)
	}
	if f.opens != 0 {
		t.Fatalf("key opens = %d, want 0", f.opens)
	}

	// The control: the same worker advertising the capability is not refused by this term.
	_, err = svc.gradeProviderBinding(context.Background(), store.Worker{ProtocolCapabilities: append(gradeCaps, capability.ProviderModelEffortV1)}, run, row)
	if errors.Is(err, ErrProviderLaneUnsupported) || errors.Is(err, errProviderEffortCapabilityMissing) {
		t.Fatalf("worker with %s: err = %v, want no effort refusal", capability.ProviderModelEffortV1, err)
	}
}

// requeueRecordingStore adds the exact-claim requeue surface recoverClaimAssembly's effort arm uses.
type requeueRecordingStore struct {
	*fakeStore
	got []store.RequeueClaimAssemblyExactParams
	n   int64
	err error
}

func (s *requeueRecordingStore) RequeueClaimAssemblyExact(_ context.Context, arg store.RequeueClaimAssemblyExactParams) (int64, error) {
	s.got = append(s.got, arg)
	return s.n, s.err
}

// The chat arm requeues the chat fenced on its exact claim (worker and generation), reports idle (nil), and
// never takes the unfenced vault-locked writer. A fence miss (0 rows) is another writer's settlement and still
// idle; a store error propagates; a store without the exact requeue fails the arm closed instead of requeueing
// unfenced.
func TestRecoverClaimAssemblyRequeuesChatOnEffortCapabilityMissing(t *testing.T) {
	run := providerBoundRow(runkind.Chat)
	run.WorkerID = pgconv.UUID(uuid.New())
	run.ClaimGeneration = 7
	want := store.RequeueClaimAssemblyExactParams{ID: run.ID, WorkerID: run.WorkerID, ClaimGeneration: 7}
	wrapped := errors.Join(errors.New("chat"), errProviderEffortCapabilityMissing)

	for _, tc := range []struct {
		name    string
		rows    int64
		storeEr error
		wantErr bool
	}{{"requeued", 1, nil, false}, {"fence miss", 0, nil, false}, {"store error", 0, errors.New("boom"), true}} {
		t.Run(tc.name, func(t *testing.T) {
			rs := &requeueRecordingStore{fakeStore: &fakeStore{}, n: tc.rows, err: tc.storeEr}
			err := New(rs, nil, testParams()).recoverClaimAssembly(context.Background(), run, wrapped)
			if (err != nil) != tc.wantErr {
				t.Fatalf("recoverClaimAssembly err = %v, want error=%v", err, tc.wantErr)
			}
			if len(rs.got) != 1 || rs.got[0] != want {
				t.Fatalf("requeue calls = %+v, want exactly %+v", rs.got, want)
			}
			if rs.requeuedRun != nil || rs.markedFailed != nil {
				t.Fatal("the chat arm used the unfenced requeue or failed the run")
			}
		})
	}

	fs := &fakeStore{}
	err := New(fs, nil, testParams()).recoverClaimAssembly(context.Background(), run, errProviderEffortCapabilityMissing)
	if !errors.Is(err, errProviderEffortCapabilityMissing) {
		t.Fatalf("store without the exact requeue: err = %v, want the sentinel returned (fail closed)", err)
	}
	if fs.requeuedRun != nil || fs.markedFailed != nil {
		t.Fatal("a store without the exact requeue fell back to an unfenced writer")
	}
}
