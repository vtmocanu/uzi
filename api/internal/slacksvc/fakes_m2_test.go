package slacksvc

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/vtmocanu/uzi/api/internal/store"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// The handlers' stores gain GetSlackDeliveryForUser (PRD #4845 x #4847 M2): the delivery verifier
// every gate card edit goes through reads it. The fakes resolve the presser's own Slack id, so the
// verified DM is the poster's default DM, as in production for a linked owner.

func (f *fakeGateStore) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	return pgtype.Text{String: "Uauth", Valid: true}, nil
}

func (f *fakeReplierStore) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	return pgtype.Text{String: "Uauth", Valid: true}, nil
}

// cardLive serves the two new close-repair queries like the SQL does: fenced to the anchor and
// bound to the closed gate, ClearSlackGateClosePendingIf touching only the flag and
// ResetSlackGateForRepost resetting the gate columns and never the decided revision.
func (c *cardLive) ClearSlackGateClosePendingIf(_ context.Context, a store.ClearSlackGateClosePendingIfParams) (store.SlackRunMessage, error) {
	if !c.fenced("ClearSlackGateClosePendingIf", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := c.row
	if !r.GateClosePending || r.GateTs != a.ExpectedGateTs || r.GateGeneration != a.ExpectedGateGeneration {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateClosePending = false
	return *r, nil
}

func (c *cardLive) ResetSlackGateForRepost(_ context.Context, a store.ResetSlackGateForRepostParams) (store.SlackRunMessage, error) {
	if !c.fenced("ResetSlackGateForRepost", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := c.row
	// ResetSlackGateForRepost refuses an anchor a claim holds ("gate_state IS DISTINCT FROM 'submitting'").
	if !r.GateClosePending || r.GateState.String == gateStateSubmitting || r.GateTs != a.ExpectedGateTs || r.GateGeneration != a.ExpectedGateGeneration {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateTs, r.GateState, r.GateGeneration, r.GateRevision = pgtype.Text{}, pgtype.Text{}, pgtype.Int4{}, pgtype.Int8{}
	r.GateClosePending = false
	r.GateClaimKind, r.GateClaimPriorState, r.GateClaimedAt, r.GateClaimID = pgtype.Text{}, pgtype.Text{}, pgtype.Timestamptz{}, pgtype.UUID{}
	return *r, nil
}

func (errAnchors) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	return pgtype.Text{String: "Uauth", Valid: true}, nil
}
