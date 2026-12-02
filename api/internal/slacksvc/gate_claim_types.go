package slacksvc

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Slack plan-gate claim seam (PRD #4847 m4): the types and interface the server adapter in
// cmd/server implements over workersvc and the store, so slacksvc stays free of a workersvc
// import. The handlers that use it (gatekeeper, replier, notifier, modals) build on this file.

var (
	// ErrGateNotWritten marks a SubmitClaimedGate failure raised BEFORE COMMIT was issued: no
	// verdict input was written, so the claim may be restored (or kept, for a superseded gate).
	// The error also matches the specific sentinel when there is one (ErrGateRevisionMismatch,
	// ErrReviseCapReached, ErrSelectionRejected, ErrPlanRevisionPending, ErrGateClaimLost,
	// ErrGateDeliveryInvalidated).
	ErrGateNotWritten = errors.New("slack: the gate decision was not written")
	// ErrGateCommitUncertain marks an error returned from COMMIT (every one, pgx.ErrTxCommitRollback
	// and *pgconn.PgError included): the verdict may or may not have landed. The claim must be
	// kept; reconciliation decides by client_ref.
	ErrGateCommitUncertain = errors.New("slack: the gate decision may or may not have been recorded")
	// ErrGateClaimLost: the anchor no longer holds the writer's claim, so nothing was written.
	ErrGateClaimLost = errors.New("slack: the gate claim is no longer held")
	// ErrGateDeliveryInvalidated: the claim is still held but the anchor's delivery was
	// invalidated (PRD #4845), so the write was refused with nothing written; the claim is restorable.
	ErrGateDeliveryInvalidated = errors.New("slack: the gate card's delivery was invalidated")
)

// A SubmitClaimedGate error that matches neither ErrGateNotWritten nor ErrGateCommitUncertain
// (a context deadline, a transport error) is unclassified and must be treated as uncertain.

// Claim kinds recorded on slack_run_messages.gate_claim_kind.
const (
	GateClaimApprove = "approve"
	GateClaimRevise  = "revise"
	GateClaimReject  = "reject"
)

// GateClaimRequest asks for the anchor claim of one gate decision.
type GateClaimRequest struct {
	RunID        uuid.UUID
	GateTS       string
	GateRevision int64 // the anchor's COALESCE(gate_revision, 0)
	// ChannelID and RootTS are the anchor's coordinates the decision was made on; the claim is
	// refused unless the anchor still has them and its delivery is live (PRD #4845).
	ChannelID string
	RootTS    string
	Kind      string
	// Allowed lists the gate_state values the claim may start from: {open}, or {open,
	// reject_pending}, {revise_pending}, {reject_pending} for the legacy reply paths.
	Allowed []string
	ClaimID uuid.UUID
}

// GateSubmitRequest is the claimed verdict write.
type GateSubmitRequest struct {
	UserID uuid.UUID
	RunID  uuid.UUID
	Kind   string // GateClaimApprove, GateClaimRevise or GateClaimReject
	Body   string // revise feedback or reject reason; ignored for approve
	Source string // agent source for approve ("repo" or "own"); empty otherwise
	// ChannelID, RootTS, GateTS, GateRevision and ClaimID bind the write to the claim: the
	// service refuses it unless the anchor (same channel and root message) still holds exactly
	// this claim.
	ChannelID    string
	RootTS       string
	GateTS       string
	GateRevision int64
	ClaimID      uuid.UUID
	// ExpectedGateRevision is the card's revision for the service's expected-revision check
	// (nil for a legacy card).
	ExpectedGateRevision *int64
}

// GateReconcileOutcome is what a claim reconciliation did.
type GateReconcileOutcome int

const (
	GateReconcileNoClaim GateReconcileOutcome = iota // the anchor does not hold this claim; edit nothing
	GateReconcileSettled
	GateReconcileRestored
	GateReconcileCleared
	GateReconcilePending // the claim is younger than 30 s and its input is not there yet
)

// GateReconcileResult is the outcome plus the anchor row as written. Edit Slack only for
// Settled, Restored and Cleared.
type GateReconcileResult struct {
	Outcome   GateReconcileOutcome
	Row       store.SlackRunMessage
	ClaimKind string
	InputKind string
}

// GateClaimer is the claim seam the gate handlers use. Every Settle/Restore/Clear reports
// whether it wrote a row: only a true result may be followed by a Slack edit.
type GateClaimer interface {
	// ClaimGate is the atomic anchor claim; won is false when the claim was lost or refused.
	ClaimGate(ctx context.Context, req GateClaimRequest) (msg store.SlackRunMessage, won bool, err error)
	// SubmitClaimedGate writes the verdict fenced by the claim. nil means the verdict landed
	// (an earlier attempt's commit included).
	SubmitClaimedGate(ctx context.Context, req GateSubmitRequest) error
	SettleGateClaim(ctx context.Context, runID, claimID uuid.UUID) (msg store.SlackRunMessage, wrote bool, err error)
	RestoreGateClaim(ctx context.Context, runID, claimID uuid.UUID) (msg store.SlackRunMessage, wrote bool, err error)
	// ClearGateClaim is the "moved on" clear: no decided revision is recorded.
	ClearGateClaim(ctx context.Context, runID, claimID uuid.UUID) (msg store.SlackRunMessage, wrote bool, err error)
	ReconcileGateClaim(ctx context.Context, runID, claimID uuid.UUID) (GateReconcileResult, error)
}
