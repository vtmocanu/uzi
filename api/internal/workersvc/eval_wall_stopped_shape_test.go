package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: eval_wall_stopped_at is a wall-stop field. SetState refuses it as a 400 (ErrInvalidState) unless
// the report is a failed wall_exceeded report of an eval trial run, before any claim, lock or write. These cases
// reach no database: the shape check precedes every transaction, and the kind check runs on the owned run read.
func TestSetStateEvalWallStoppedAtShapeRefused(t *testing.T) {
	stopped := "2030-01-02T03:04:05Z"
	generation := int64(1)
	for _, tc := range []struct {
		name string
		kind string
		req  StateRequest
	}{
		{name: "running eval trial", kind: "eval_trial", req: StateRequest{State: "running"}},
		{name: "question on an eval trial", kind: "eval_trial", req: StateRequest{State: "awaiting_input"}},
		{name: "completed eval trial", kind: "eval_trial", req: StateRequest{State: "completed"}},
		{name: "another failure reason", kind: "eval_trial", req: StateRequest{State: "failed", FailureReason: ptr("artifact_capture")}},
		{name: "no failure reason", kind: "eval_trial", req: StateRequest{State: "failed"}},
		{name: "a wall report of an issue run", kind: "issue", req: StateRequest{State: "failed", FailureReason: ptr(evalWallExceeded)}},
		{name: "a running report of an issue run", kind: "issue", req: StateRequest{State: "running"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := worker()
			fs := &fakeStore{runOwned: store.Run{ID: uuid.New(), WorkerID: pgconv.UUID(w.ID), Kind: tc.kind, Status: "running", ClaimGeneration: generation}}
			svc := New(fs, newBox(t), testParams())
			req := tc.req
			req.EvalWallStoppedAt, req.ClaimGeneration = &stopped, &generation
			if _, applied, err := svc.SetState(context.Background(), w, fs.runOwned.ID, req); !errors.Is(err, ErrInvalidState) || applied {
				t.Fatalf("SetState applied=%t err=%v, want ErrInvalidState", applied, err)
			}
		})
	}
}
