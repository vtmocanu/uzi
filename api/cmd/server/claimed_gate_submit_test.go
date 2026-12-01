package main

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The production adapter must hand the service a Precondition and the claim id as ClientRef for
// every claim kind, or a late writer would not be fenced and its input could not be reconciled.
func TestSubmitClaimedGateWiresPreconditionAndClientRef(t *testing.T) {
	for kind, wantKind := range map[string]string{
		slacksvc.GateClaimApprove: "approve_plan",
		slacksvc.GateClaimRevise:  "revise_plan",
		slacksvc.GateClaimReject:  "reject_plan",
	} {
		t.Run(kind, func(t *testing.T) {
			claimID := uuid.New()
			calls := 0
			fake := func(_ context.Context, _, _ uuid.UUID, gotKind, _ string, _ *workersvc.AgentSelection, opts workersvc.SubmitInputOptions) (workersvc.SubmitInputResult, error) {
				calls++
				if gotKind != wantKind {
					t.Errorf("kind = %q, want %q", gotKind, wantKind)
				}
				if opts.Precondition == nil {
					t.Error("Precondition is nil")
				}
				if opts.PostWrite == nil {
					t.Error("PostWrite is nil: the claimed path must record the decided revision in the verdict's own transaction")
				}
				if opts.ClientRef != claimID {
					t.Errorf("ClientRef = %v, want claim id %v", opts.ClientRef, claimID)
				}
				return workersvc.SubmitInputResult{}, nil
			}
			err := submitClaimedGate(context.Background(), slacksvc.GateSubmitRequest{
				UserID: uuid.New(), RunID: uuid.New(), Kind: kind, Source: "repo", Body: "x",
				ChannelID: "C1", RootTS: "1.1", GateTS: "2.2", GateRevision: 3, ClaimID: claimID,
			}, fake)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if calls != 1 {
				t.Fatalf("submit calls = %d, want 1", calls)
			}
		})
	}
}
