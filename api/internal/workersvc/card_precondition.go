package workersvc

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Slack live run card write seam (PRD #4846). A press on the card's Cancel run button is written
// through SubmitInputOptions.CardAnchor: one READ COMMITTED transaction that takes its row locks in
// the canonical order worker -> run -> anchor -> users (see runLockedCardTx), so the anchor, the
// owner's Slack link and the pending-outcome decision are all checked against the SAME committed
// state the cancel is written under.

var (
	// ErrCardAnchorMoved is what SlackCardPrecondition returns when the run's Slack anchor is
	// missing, names another channel or root message, or has its delivery invalidated: the card the
	// press was made on is no longer the run's card. Nothing was written.
	ErrCardAnchorMoved = errors.New("the card this press was made on is no longer the run's card")
	// ErrCardRetry is what runLockedCardTx returns when the run's worker kept changing between the
	// unlocked worker read and the run lock on both attempts. Nothing was written; the press can
	// simply be repeated.
	ErrCardRetry = errors.New("the run moved while it was being locked; try again")
)

// CardAnchor names the card message a press was made on and the Slack member who made it. The
// handler fills it from the verified interactive callback; the transaction re-checks every field
// under row locks (SlackCardPrecondition for the message, Queries.LockSlackActorForShare for the
// presser's link to the run's owner).
type CardAnchor struct {
	// ChannelID and RootTS are the coordinates of the card's root message (the anchor row's
	// channel_id and root_ts).
	ChannelID string
	RootTS    string
	// PresserSlackID is the Slack member id of the authenticated presser, which must be the run
	// owner's confirmed, active, notify-on resolved id at write time.
	PresserSlackID string
}

// SlackCardPrecondition builds the precondition a card write runs under the run lock. It locks the
// run's slack_run_messages row (store.LockSlackRunMessageForUpdate, the same row lock the plan-gate
// and answer preconditions take) and returns ErrCardAnchorMoved unless the anchor exists, still
// names channelID and rootTS, and its delivery is not invalidated (PRD #4845: an invalidated
// delivery is a card that is being or has been replaced). Any other error is a store failure and is
// returned as is; either way nothing was written. An invalidation or swap that committed before this
// lock refuses the press; a later one waits for the caller's COMMIT.
func SlackCardPrecondition(channelID, rootTS string) func(context.Context, *store.Queries, store.Run) error {
	return func(ctx context.Context, q *store.Queries, run store.Run) error {
		m, err := q.LockSlackRunMessageForUpdate(ctx, run.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCardAnchorMoved
		}
		if err != nil {
			return err
		}
		if m.DeliveryInvalidatedAt.Valid || m.ChannelID != channelID || m.RootTs != rootTS {
			return ErrCardAnchorMoved
		}
		return nil
	}
}
