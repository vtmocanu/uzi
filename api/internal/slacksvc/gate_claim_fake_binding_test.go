package slacksvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The fake claimer binds a verdict write to the claim's coordinates, not only its id: a request
// that names the right claim id but a different run, channel, root, gate ts or revision lands
// nothing, so a handler building the request from the wrong anchor fields fails its test.
func TestFakeClaimerSubmitIsBoundToTheClaimCoordinates(t *testing.T) {
	runID, claimID := uuid.New(), uuid.New()
	heldAnchor := func(gateTS pgtype.Text) store.SlackRunMessage {
		a := withRevision(openGateAnchor(runID), gateRev7)
		a.GateTs = gateTS
		a.GateState = pgtype.Text{String: gateStateSubmitting, Valid: true}
		a.GateClaimID = pgtype.UUID{Bytes: claimID, Valid: true}
		return a
	}
	good := GateSubmitRequest{
		RunID: runID, Kind: GateClaimApprove, ChannelID: "D1", RootTS: "root1",
		GateTS: "gts", GateRevision: gateRev7, ClaimID: claimID,
	}
	valid := pgtype.Text{String: "gts", Valid: true}

	cases := []struct {
		name   string
		gateTS pgtype.Text // the anchor's gate ts
		mutate func(*GateSubmitRequest)
		ok     bool
	}{
		{"matching", valid, func(*GateSubmitRequest) {}, true},
		{"run id", valid, func(r *GateSubmitRequest) { r.RunID = uuid.New() }, false},
		{"channel", valid, func(r *GateSubmitRequest) { r.ChannelID = "D9" }, false},
		{"root", valid, func(r *GateSubmitRequest) { r.RootTS = "root9" }, false},
		{"gate ts", valid, func(r *GateSubmitRequest) { r.GateTS = "other" }, false},
		// The request names an empty gate ts, so only the anchor's validity clause can refuse it.
		{"gate ts invalid on the anchor", pgtype.Text{}, func(r *GateSubmitRequest) { r.GateTS = "" }, false},
		{"revision", valid, func(r *GateSubmitRequest) { r.GateRevision = gateRev7 + 1 }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := newFakeClaimer(heldAnchor(tc.gateTS))
			req := good
			tc.mutate(&req)
			err := cl.SubmitClaimedGate(context.Background(), req)
			_, landed := cl.landed[claimID]
			if tc.ok {
				if err != nil || !landed {
					t.Fatalf("matching request: err=%v landed=%v", err, landed)
				}
				return
			}
			if !errors.Is(err, ErrGateClaimLost) || !errors.Is(err, ErrGateNotWritten) || landed {
				t.Fatalf("mismatched request must lose the claim and write nothing: err=%v landed=%v", err, landed)
			}
		})
	}
}
