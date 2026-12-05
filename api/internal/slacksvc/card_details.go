package slacksvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CardDetailsStore is the slice of the store the live card's details toggle needs (issue #4952):
// the owner's stored show_run_details. A missing row is pgx.ErrNoRows. The card shows its details
// only on an explicit stored true: no store, no row or a read error all render the compact card.
// It is not part of NotifierStore. *store.Queries satisfies it.
type CardDetailsStore interface {
	GetSlackShowRunDetails(ctx context.Context, userID uuid.UUID) (bool, error)
}

// WithCardDetails wires the details preference store. Details render only on an explicit stored
// true; without it, or with no row or a failed read, an active card renders compact. A lookup
// failure does not abort rendering: the card renders compact and the write proceeds. The lookup
// runs synchronously under its own child deadline (cardDetailsReadTimeout), which cancels the read;
// the writer waits for the store call to return, so a slow lookup can delay this write and the
// writes queued behind it (no elapsed-time guarantee is made). Posts and edits keep the parent
// context.
func WithCardDetails(s CardDetailsStore) NotifierOption {
	return func(n *Notifier) { n.cardDetails = s }
}

// cardShowsDetails reports whether the owner's card shows run details: true only on an explicit
// stored true. A nil store makes no read and answers false; no row answers false; a read error is
// logged and answers false. A lookup failure never aborts rendering: the card renders compact and
// the write proceeds. The lookup runs synchronously under its own child deadline
// (cardDetailsReadTimeout) derived from ctx, which cancels the read; the writer waits for the
// store call to return, so a slow lookup can delay this write and the writes queued behind it (no
// elapsed-time guarantee is made). Only the lookup gets the child context; the caller's posts and
// edits keep the parent ctx.
func (n *Notifier) cardShowsDetails(ctx context.Context, userID uuid.UUID) bool {
	if n.cardDetails == nil {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, n.cards.detailsReadTimeout)
	defer cancel()
	show, err := n.cardDetails.GetSlackShowRunDetails(lctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		n.logf("card: load run details preference", err)
		return false
	}
	return show
}
