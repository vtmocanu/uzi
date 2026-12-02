package workersvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The Slack live run card's owner controls (PRD #4846). CancelFromCard is the Cancel run button's
// write; runLockedCardTx (card_tx.go) is the locked transaction it and the card's other controls
// share.

var (
	// ErrCardAnchorMoved is what SlackCardPrecondition returns when the run has no Slack anchor, or
	// its anchor names another channel or root message: the card the press was made on is not the
	// run's card. Nothing was written.
	ErrCardAnchorMoved = errors.New("the card this press was made on is no longer the run's card")
	// ErrCardDeliveryInvalidated is what SlackCardPrecondition returns when the anchor still names
	// the card's channel and root message but its delivery was invalidated (PRD #4845): the card is
	// being or has been replaced. Nothing was written.
	ErrCardDeliveryInvalidated = errors.New("the card's delivery was invalidated")
)

// CardAnchor names the card message a press was made on and the Slack member who made it. The
// handler fills it from the verified interactive callback; the card transaction re-checks every
// field under row locks (SlackCardPrecondition for the message, store.Queries.LockSlackActorForShare
// for the presser's link to the run's owner).
type CardAnchor struct {
	// ChannelID and RootTS are the coordinates of the card's root message: the anchor row's
	// channel_id and root_ts.
	ChannelID string
	RootTS    string
	// PresserSlackID is the Slack member id of the authenticated presser. It must be the run
	// owner's confirmed, active, notify-on resolved id when the transaction locks the owner's row.
	PresserSlackID string
	// OnCommitted, when set, is called once after the press's COMMIT succeeded and before the
	// post-commit fan-out, on the caller's goroutine. It is never called when the press was refused
	// or failed, nor when COMMIT's outcome is unknown. The Slack handler passes the card's decision
	// refresh here, so the refresh is requested before the run's own state fan-out reaches the card.
	OnCommitted func()
}

// SlackCardPrecondition builds the anchor check a card write runs under the run lock. It locks the
// run's slack_run_messages row (store.LockSlackRunMessageForUpdate, the row lock the plan-gate and
// answer preconditions take) and returns ErrCardAnchorMoved when the run has no anchor or the
// anchor's coordinates differ from channelID and rootTS, and ErrCardDeliveryInvalidated when the
// coordinates match but the delivery is invalidated. Any other error is a store failure and is
// returned as it is; either way nothing was written. The anchor row stays locked until the
// caller's COMMIT or rollback.
func SlackCardPrecondition(channelID, rootTS string) func(context.Context, *store.Queries, store.Run) error {
	return func(ctx context.Context, q *store.Queries, run store.Run) error {
		m, err := q.LockSlackRunMessageForUpdate(ctx, run.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCardAnchorMoved
		}
		if err != nil {
			return err
		}
		if m.ChannelID != channelID || m.RootTs != rootTS {
			return ErrCardAnchorMoved
		}
		if m.DeliveryInvalidatedAt.Valid {
			return ErrCardDeliveryInvalidated
		}
		return nil
	}
}

// CancelFromCard cancels userID's run from the Slack run card: the Cancel run button. It runs the
// owner cancel branch of submitInputForRun unchanged on a tx-bound facade inside runLockedCardTx
// (worker, run, anchor and users locked, settings admission not taken), so a run without a live
// poller is cancelled server-side and a run with one gets the cancel input and its stop stamps.
// reason is the stop reason stored on the run (the Slack adapter passes "cancelled from Slack").
//
// The pending-terminal-outcome discard is never offered: a run with a journaled pending outcome
// returns ErrOutcomePendingConfirmationRequired and nothing is written. The anchor, the presser's
// Slack link and the eval-owned-run refusal are decided under the locks (see runLockedCardTx for the
// errors). Every COMMIT error wraps ErrCommitUncertain, and every error before COMMIT that is not a
// typed refusal wraps ErrGateTxNotStarted.
//
// After a successful COMMIT, and only then, anchor.OnCommitted runs when set, and then the
// server-side terminal fan-out that was captured while the transaction ran, on s. A live-poller
// cancel has no fan-out (the worker's own terminal report fans out later), so only OnCommitted runs.
func (s *Service) CancelFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, anchor CardAnchor) (SubmitInputResult, error) {
	var (
		res    SubmitInputResult
		fanOut func(*Service)
	)
	// submitInputForRun captures the context it is given in the fan-out closure it hands to the
	// sink, and runLockedCardTx cancels its operation context when it returns, which is before the
	// fan-out runs. The cancel arm therefore runs on armCtx: the request context, which also ends
	// when the operation context ends while the transaction is open (the AfterFunc below), and which
	// this function cancels only after the fan-out. TestCardCancelSettlesTheScopeInputLiveDB pins it:
	// the fan-out's scope-input settle fails on an ended context.
	armCtx, endArm := context.WithCancel(ctx)
	defer endArm()
	err := s.runLockedCardTx(ctx, userID, runID, anchor, true, nil,
		func(opCtx context.Context, _ pgx.Tx, q *store.Queries, run store.Run) error {
			stop := context.AfterFunc(opCtx, endArm)
			defer stop()
			// The tx-bound facade has no broadcaster, so the fan-out is captured, not run, here.
			r, err := s.boundClaimControlService(q).submitInputForRun(armCtx, userID, runID, run, "cancel", reason, nil,
				SubmitInputOptions{fanOutSink: &fanOut})
			if err != nil {
				return err
			}
			res = r
			return nil
		})
	if err != nil {
		return SubmitInputResult{}, err
	}
	if anchor.OnCommitted != nil {
		anchor.OnCommitted()
	}
	if fanOut != nil {
		fanOut(s)
	}
	return res, nil
}
