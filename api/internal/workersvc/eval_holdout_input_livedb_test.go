package workersvc

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestClaimedRejectEvalHoldoutLiveDB(t *testing.T) {
	f, before := newClaimedHoldoutFixture(t)
	bcast := &gateBcast{}
	f.svc.SetBroadcaster(bcast)

	// A queued, workerless run would otherwise take the server-side reject path.
	_, err := f.submit(before.ID, "reject_plan", nil, SubmitInputOptions{ClientRef: uuid.New()})
	assertClaimedHoldoutRefused(t, f, before, err)
	if got := bcast.seen(); len(got) != 0 {
		t.Errorf("reject fan-out published states %v, want none", got)
	}
	var pendingFanOut bool
	if err := f.pool.QueryRow(f.ctx, `SELECT EXISTS (
		SELECT 1 FROM server_side_reject_fanouts WHERE run_id = $1
	)`, before.ID).Scan(&pendingFanOut); err != nil {
		t.Fatalf("read reject fan-out marker: %v", err)
	}
	if pendingFanOut {
		t.Error("reject left a durable fan-out marker")
	}
}

func TestClaimedApproveEvalHoldoutLiveDB(t *testing.T) {
	t.Run("ClientRef only", func(t *testing.T) {
		f, before := newClaimedHoldoutFixture(t)
		_, err := f.submit(before.ID, "approve_plan", nil, SubmitInputOptions{ClientRef: uuid.New()})
		assertClaimedHoldoutRefused(t, f, before, err)
	})

	t.Run("recording precondition", func(t *testing.T) {
		f, before := newClaimedHoldoutFixture(t)
		callbackCalls := 0
		_, err := f.submit(before.ID, "approve_plan", nil, SubmitInputOptions{
			ClientRef: uuid.New(),
			Precondition: func(context.Context, *store.Queries, store.Run) error {
				callbackCalls++
				return nil
			},
		})
		if callbackCalls != 0 {
			t.Errorf("approval precondition callback called %d times, want 0", callbackCalls)
		}
		assertClaimedHoldoutRefused(t, f, before, err)
	})
}

func newClaimedHoldoutFixture(t *testing.T) (*gateFix, store.Run) {
	t.Helper()
	f := newGateFix(t, 3) // Binds the service's transaction beginner to the live pool.
	runID := uuid.New()
	f.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, worker_id, issue_title, issue_description, status)
		VALUES ($1, $2, $3, $4, NULL, NULL, 'Holdout', '', 'queued')`, runID, f.userID, f.repoID, runkind.EvalHoldout)
	before, err := f.q.GetRunByID(f.ctx, runID)
	if err != nil {
		t.Fatalf("read holdout before submission: %v", err)
	}
	return f, before
}

func assertClaimedHoldoutRefused(t *testing.T, f *gateFix, before store.Run, submitErr error) {
	t.Helper()
	if !errors.Is(submitErr, ErrEvalInputNotAllowed) {
		t.Errorf("claimed submission error = %v, want ErrEvalInputNotAllowed", submitErr)
	}
	after, err := f.q.GetRunByID(f.ctx, before.ID)
	if err != nil {
		t.Fatalf("read holdout after submission: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("holdout run row changed: status %q -> %q, stop_kind %+v -> %+v",
			before.Status, after.Status, before.StopKind, after.StopKind)
	}
	var inputs []string
	if err := f.pool.QueryRow(f.ctx, `SELECT ARRAY(
		SELECT kind FROM run_user_inputs WHERE run_id = $1 ORDER BY id
	)`, before.ID).Scan(&inputs); err != nil {
		t.Fatalf("read holdout inputs: %v", err)
	}
	if len(inputs) != 0 {
		t.Errorf("claimed submission wrote inputs %v, want none", inputs)
	}
}
