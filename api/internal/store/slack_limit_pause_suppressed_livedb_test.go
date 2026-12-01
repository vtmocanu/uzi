package store_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// TestSetSlackRunLimitPauseSuppressedLiveDB pins PRD #4849's Card-only park marker against a
// REAL Postgres: the pause marker and the suppression marker land in one statement, the write is
// fenced on the caller's anchor like SetSlackRunLimitPause, and the marker survives an anchor
// swap. Skipped unless UZI_TEST_DATABASE_URL is set (e2e/run-store-it.sh provides one).
func TestSetSlackRunLimitPauseSuppressedLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	at := pgtype.Timestamptz{Time: fixedAt(), Valid: true}
	params := func(id uuid.UUID, ch, root string) store.SetSlackRunLimitPauseSuppressedParams {
		return store.SetSlackRunLimitPauseSuppressedParams{RunID: id, ChannelID: ch, RootTs: root, At: at, ParkKind: saTxt("limit_wait")}
	}

	t.Run("sets the pause and the suppression marker together", func(t *testing.T) {
		id, ch, root, before := saAnchor(fx)
		if before.LimitPausedAt.Valid || before.ParkKind.Valid || before.ParkSuppressedAt.Valid {
			t.Fatalf("a fresh anchor carries park markers: %+v", before)
		}
		row, err := fx.q.SetSlackRunLimitPauseSuppressed(fx.ctx, params(id, ch, root))
		saOK(t, "set", err)
		if !row.LimitPausedAt.Valid || !row.LimitPausedAt.Time.Equal(fixedAt()) || !row.ParkSuppressedAt.Valid {
			t.Fatalf("returned row = %+v, want limit_paused_at %v and park_suppressed_at set", row, fixedAt())
		}
		stored := saGet(fx, id)
		if !stored.LimitPausedAt.Valid || !stored.LimitPausedAt.Time.Equal(fixedAt()) ||
			stored.ParkKind.String != "limit_wait" || !stored.ParkKind.Valid ||
			!stored.ParkSuppressedAt.Valid || !stored.ParkSuppressedAt.Time.Equal(fixedAt()) {
			t.Fatalf("limit_paused_at, park_kind and park_suppressed_at must all be set to the episode: %+v", stored)
		}
	})

	t.Run("refused on wrong coordinates or an invalidated delivery", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		_, err := fx.q.SetSlackRunLimitPauseSuppressed(fx.ctx, params(id, ch+"x", root))
		saNoRows(t, "wrong channel", err)
		_, err = fx.q.SetSlackRunLimitPauseSuppressed(fx.ctx, params(id, ch, root+"x"))
		saNoRows(t, "wrong root_ts", err)
		if got := saGet(fx, id); got.LimitPausedAt.Valid || got.ParkKind.Valid || got.ParkSuppressedAt.Valid {
			t.Fatalf("a refused write left a marker: %+v", got)
		}
		_, err = fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch, RootTs: root})
		saOK(t, "invalidate", err)
		_, err = fx.q.SetSlackRunLimitPauseSuppressed(fx.ctx, params(id, ch, root))
		saNoRows(t, "invalidated delivery", err)
		if got := saGet(fx, id); got.LimitPausedAt.Valid || got.ParkKind.Valid || got.ParkSuppressedAt.Valid {
			t.Fatalf("a write on an invalidated delivery left a marker: %+v", got)
		}
	})

	t.Run("survives an anchor swap", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		_, err := fx.q.SetSlackRunLimitPauseSuppressed(fx.ctx, params(id, ch, root))
		saOK(t, "set", err)
		_, err = fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch, RootTs: root})
		saOK(t, "invalidate", err)
		row, err := fx.q.SwapSlackRunAnchor(fx.ctx, store.SwapSlackRunAnchorParams{RunID: id, OldChannelID: ch, OldRootTs: root,
			NewChannelID: "D-swapped", NewRootTs: "root-swapped"})
		saOK(t, "swap", err)
		if row.ChannelID != "D-swapped" {
			t.Fatalf("swap did not install the new anchor: %+v", row)
		}
		if !row.ParkSuppressedAt.Valid || !row.ParkSuppressedAt.Time.Equal(fixedAt()) ||
			!row.LimitPausedAt.Valid || row.ParkKind.String != "limit_wait" {
			t.Fatalf("the swap must keep the pause and the suppression marker: %+v", row)
		}
	})
}
