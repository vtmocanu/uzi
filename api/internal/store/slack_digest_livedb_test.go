package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4850 M2 store seam, against a REAL Postgres: migration 00602 (round trip, CHECKs), the
// digest-time preference write, the overflow counter bound to the row a message read, the counter
// sweep gated on recovery, the seven-day Digest-only retention (claim time is the boundary), and
// the digest's read queries. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres
// (./e2e/run-store-it.sh). The fixtures come from slack_quiet_livedb_test.go.

// digestMigrationVersion returns the goose version of the digest migration by its file name, so a
// renumber at landing needs no edit here.
func digestMigrationVersion(t *testing.T) int64 {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_slack_digest.sql") {
			var v int64
			if _, err := fmt.Sscanf(e.Name(), "%d_", &v); err != nil {
				t.Fatalf("parse %s: %v", e.Name(), err)
			}
			return v
		}
	}
	t.Fatal("no migration named *_slack_digest.sql")
	return 0
}

// seed bulk-inserts n unowned counted rows of the route for the owner, "outcome" class, keys
// prefix:1..n, with created_at one second apart (oldest first, the newest one second old), and
// returns their ids oldest first. It bypasses the bound on purpose: the next DeferSlackItem is the
// statement under test.
func (fx *quietFx) seed(t *testing.T, owner uuid.UUID, route string, n int, prefix string) []uuid.UUID {
	t.Helper()
	fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, created_at)
		SELECT $1, 'outcome', $2::text || i, $3, 'k', now() - make_interval(secs => ($4::int - i + 1))
		FROM generate_series(1, $4::int) i`, owner, prefix+":", route, n)
	rows, err := fx.pool.Query(fx.ctx, `SELECT id FROM slack_deferred_items WHERE user_id = $1 AND item_key LIKE $2 ORDER BY created_at`, owner, prefix+":%")
	if err != nil {
		t.Fatalf("seed ids: %v", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if len(ids) != n {
		t.Fatalf("seeded %d rows, want %d", len(ids), n)
	}
	return ids
}

// deferRoute defers one "outcome" row of the route through the statement under test.
func (fx *quietFx) deferRoute(t *testing.T, owner uuid.UUID, route, key string) store.DeferSlackItemRow {
	t.Helper()
	row, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{
		UserID: owner, Class: "outcome", ItemKey: key, Route: route, Kind: "k",
	})
	if err != nil {
		t.Fatalf("DeferSlackItem(%s, %s): %v", route, key, err)
	}
	return row
}

// counterRow is the owner's live overflow row of the route.
type counterRow struct {
	ID        uuid.UUID
	Folded    int32
	CreatedAt time.Time
	Route     string
}

func (fx *quietFx) counter(t *testing.T, owner uuid.UUID, route string) (counterRow, bool) {
	t.Helper()
	var c counterRow
	err := fx.pool.QueryRow(fx.ctx, `SELECT id, folded, created_at, route FROM slack_deferred_items
		WHERE user_id = $1 AND item_key = $2 AND consumed_at IS NULL`, owner, "overflow:"+route).Scan(&c.ID, &c.Folded, &c.CreatedAt, &c.Route)
	if errors.Is(err, pgx.ErrNoRows) {
		return counterRow{}, false
	}
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	return c, true
}

func (fx *quietFx) mustCounter(t *testing.T, owner uuid.UUID, route string) counterRow {
	t.Helper()
	c, ok := fx.counter(t, owner, route)
	if !ok {
		t.Fatalf("no live %s overflow row for the owner", route)
	}
	return c
}

// plantCounter inserts a live overflow row directly.
func (fx *quietFx) plantCounter(t *testing.T, owner uuid.UUID, route string, folded int, age time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	fx.exec(t, `INSERT INTO slack_deferred_items (id, user_id, class, item_key, route, kind, folded, created_at)
		VALUES ($1, $2, 'overflow', $3, $4, 'overflow', $5, now() - make_interval(secs => $6))`,
		id, owner, "overflow:"+route, route, folded, age.Seconds())
	return id
}

// sendRow inserts one scheduled-send row directly (no rows owned).
func (fx *quietFx) sendRow(t *testing.T, owner uuid.UUID, kind, slot, state string, boot uuid.UUID, reported int32, overflowItem any) uuid.UUID {
	t.Helper()
	id := uuid.New()
	fx.exec(t, `INSERT INTO slack_scheduled_sends (id, user_id, kind, slot, state, owner_instance, send_started_at, overflow_reported, overflow_item_id)
		VALUES ($1, $2, $3, $4, $5, $6, CASE WHEN $5 = 'sending' THEN now() END, $7, $8)`, id, owner, kind, slot, state, boot, reported, overflowItem)
	return id
}

// claimDigest claims the owner's digest slot, owning every digest row the retention rule allows.
func (fx *quietFx) claimDigest(t *testing.T, owner uuid.UUID, slot string) store.ClaimAndOwnSlackSendRow {
	t.Helper()
	row, err := fx.q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{
		UserID: owner, Kind: "digest", Slot: slot, Boot: fx.boot, SlotEnd: quietTS(time.Now().Add(time.Hour)),
	})
	if err != nil {
		t.Fatalf("ClaimAndOwnSlackSend(digest, %s): %v", slot, err)
	}
	return row
}

func (fx *quietFx) sweep(t *testing.T, includeOverflow bool, lim int32) int64 {
	t.Helper()
	n, err := fx.q.DeleteExpiredSlackDeferredItems(fx.ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: includeOverflow, Lim: lim})
	if err != nil {
		t.Fatalf("DeleteExpiredSlackDeferredItems(%v, %d): %v", includeOverflow, lim, err)
	}
	return n
}

func (fx *quietFx) setCreatedAt(t *testing.T, id uuid.UUID, age string) {
	t.Helper()
	fx.exec(t, `UPDATE slack_deferred_items SET created_at = now() - $2::interval WHERE id = $1`, id, age)
}

func (fx *quietFx) renderedIDs(t *testing.T, claim uuid.UUID) map[uuid.UUID]store.ListSlackOwnedItemsRow {
	t.Helper()
	rows, err := fx.q.ListSlackOwnedItems(fx.ctx, claim)
	if err != nil {
		t.Fatalf("ListSlackOwnedItems: %v", err)
	}
	m := make(map[uuid.UUID]store.ListSlackOwnedItemsRow, len(rows))
	for _, r := range rows {
		m[r.ID] = r
	}
	return m
}

// ---------------------------------------------------------------------------------------------

// The overflow counter a message read is the only row its settle may decrement. Session B owns 199
// digest rows and renders counter X; session A then deletes X; two further deferrals evict a row
// into a REPLACEMENT counter Y (a new id). Whichever way B settles, Y keeps its count.
func TestSlackDigestOverflowBoundToRenderedCounterLiveDB(t *testing.T) {
	settles := []struct {
		name   string
		settle func(t *testing.T, fx *quietFx, claim uuid.UUID)
	}{
		{"recovered ambiguous under a foreign boot", func(t *testing.T, fx *quietFx, claim uuid.UUID) {
			res, err := fx.q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: uuid.New(), StaleSecs: 3600})
			if err != nil || res.Ambiguous != 1 {
				t.Fatalf("recover = %+v (%v), want the one sending claim ambiguous", res, err)
			}
		}},
		{"finished posted", func(t *testing.T, fx *quietFx, claim uuid.UUID) {
			res, err := fx.q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: claim, Boot: fx.boot})
			if err != nil || res.Fenced != 1 || res.Consumed != 199 {
				t.Fatalf("finish posted = %+v (%v), want fenced with 199 consumed", res, err)
			}
		}},
		{"finished ambiguous", func(t *testing.T, fx *quietFx, claim uuid.UUID) {
			res, err := fx.q.FinishSlackSendAmbiguous(fx.ctx, store.FinishSlackSendAmbiguousParams{ID: claim, Boot: fx.boot})
			if err != nil || res.Fenced != 1 || res.Consumed != 199 {
				t.Fatalf("finish ambiguous = %+v (%v), want fenced with 199 consumed", res, err)
			}
		}},
	}
	for _, c := range settles {
		t.Run(c.name, func(t *testing.T) {
			fx := newQuietFx(t)
			u := fx.user(t)

			// 200 digest rows, then a 201st deferral evicts the oldest into counter X; drop one more
			// row so that B owns exactly 199.
			fx.seed(t, u, "digest", 200, "seed")
			fx.deferRoute(t, u, "digest", "extra:0")
			x := fx.mustCounter(t, u, "digest")
			if x.Folded != 1 || x.Route != "digest" {
				t.Fatalf("counter X = %+v, want folded 1 on the digest route", x)
			}
			fx.exec(t, `DELETE FROM slack_deferred_items WHERE id = (SELECT id FROM slack_deferred_items
				WHERE user_id = $1 AND class <> 'overflow' AND consumed_at IS NULL ORDER BY created_at LIMIT 1)`, u)

			// B claims, reads X through the render query, and starts with X's id.
			claim := fx.claimDigest(t, u, "2026-12-01")
			if len(claim.OwnedIds) != 199 {
				t.Fatalf("B owns %d rows, want 199", len(claim.OwnedIds))
			}
			rendered := fx.renderedIDs(t, claim.ClaimID)
			if r, ok := rendered[x.ID]; !ok || r.Class != "overflow" || r.Folded != 1 {
				t.Fatalf("the render query did not read counter X: %+v", rendered[x.ID])
			}
			n, err := fx.q.MarkSlackSendStarted(fx.ctx, store.MarkSlackSendStartedParams{
				ID: claim.ClaimID, Boot: fx.boot, OverflowReported: 1, OverflowItemID: quietUUID(x.ID),
			})
			if err != nil || n != 1 {
				t.Fatalf("MarkSlackSendStarted: n=%d err=%v", n, err)
			}
			if got := quietScalar[pgtype.UUID](t, fx, `SELECT overflow_item_id FROM slack_scheduled_sends WHERE id = $1`, claim.ClaimID); got != quietUUID(x.ID) {
				t.Fatalf("recorded overflow_item_id = %v, want %v", got, x.ID)
			}

			// Session A deletes X AFTER B read it and BEFORE the deferral that creates Y.
			sessionA, err := fx.pool.Acquire(fx.ctx)
			if err != nil {
				t.Fatalf("acquire session A: %v", err)
			}
			defer sessionA.Release()
			if tag, err := sessionA.Exec(fx.ctx, `DELETE FROM slack_deferred_items WHERE id = $1`, x.ID); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("session A delete X: %v (%d rows)", err, tag.RowsAffected())
			}
			// r1 then r2: B owns 199, so r2's deferral evicts r1 into a replacement counter.
			fx.deferRoute(t, u, "digest", "r:1")
			fx.deferRoute(t, u, "digest", "r:2")
			y := fx.mustCounter(t, u, "digest")
			if y.ID == x.ID || y.Route != "digest" || y.Folded != 1 {
				t.Fatalf("replacement counter Y = %+v (X was %v), want a new id on the digest route with folded 1 BEFORE B settles", y, x.ID)
			}

			c.settle(t, fx, claim.ClaimID)

			after := fx.mustCounter(t, u, "digest")
			if after.ID != y.ID || after.Folded != 1 {
				t.Fatalf("after B settled, Y = %+v, want id %v folded 1 (an earlier report must not decrement a replacement)", after, y.ID)
			}
		})
	}
}

// A digest counter is as old as the oldest notice it counts, and a notice older than seven days is
// past its retention: it is never counted, an expired counter stops rendering and takes no folds,
// and the gated sweep deletes it so the next fold starts a new counter.
func TestSlackDigestCounterAgeLiveDB(t *testing.T) {
	t.Run("a counter renders while its oldest notice is under 7 days, then expires and is replaced", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		ids := fx.seed(t, u, "digest", 200, "seed")
		fx.setCreatedAt(t, ids[0], "6 days")
		fx.deferRoute(t, u, "digest", "extra:0") // evicts the 6-day-old notice
		x := fx.mustCounter(t, u, "digest")
		if x.Folded != 1 || time.Since(x.CreatedAt) < 5*24*time.Hour || time.Since(x.CreatedAt) > 7*24*time.Hour {
			t.Fatalf("counter = %+v, want folded 1 aged like the evicted 6-day-old notice", x)
		}
		send := fx.sendRow(t, u, "digest", "2026-12-01", "claimed", fx.boot, 0, nil)
		if _, ok := fx.renderedIDs(t, send)[x.ID]; !ok {
			t.Fatal("a counter whose oldest notice is 6 days old must render")
		}

		fx.setCreatedAt(t, x.ID, "7 days 1 minute")
		if _, ok := fx.renderedIDs(t, send)[x.ID]; ok {
			t.Fatal("a counter whose oldest notice is past 7 days must not render")
		}
		// It takes no fold: the evicted fresh notice is not added.
		fx.deferRoute(t, u, "digest", "extra:1")
		if got := fx.mustCounter(t, u, "digest"); got.ID != x.ID || got.Folded != 1 {
			t.Fatalf("expired counter after a fold = %+v, want unchanged (id %v, folded 1)", got, x.ID)
		}
		// The ungated sweep leaves it; the gated one deletes it.
		if n := fx.sweep(t, false, 100); n != 0 || !fx.exists(t, x.ID) {
			t.Fatalf("sweep without include_overflow deleted n=%d, exists=%v", n, fx.exists(t, x.ID))
		}
		if n := fx.sweep(t, true, 100); n != 1 || fx.exists(t, x.ID) {
			t.Fatalf("sweep with include_overflow deleted n=%d, exists=%v, want the expired counter only", n, fx.exists(t, x.ID))
		}
		// The next fold inserts a new counter with a new id.
		fx.deferRoute(t, u, "digest", "extra:2")
		y := fx.mustCounter(t, u, "digest")
		if y.ID == x.ID || y.Folded != 1 || time.Since(y.CreatedAt) > 7*24*time.Hour {
			t.Fatalf("new counter = %+v, want a new id, folded 1, a live age", y)
		}
	})

	t.Run("a fold keeps the oldest age; a counter at zero takes a fresh age", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		ids := fx.seed(t, u, "digest", 200, "seed")
		fx.setCreatedAt(t, ids[0], "6 days")
		fx.deferRoute(t, u, "digest", "extra:0")
		x := fx.mustCounter(t, u, "digest")
		fx.deferRoute(t, u, "digest", "extra:1") // evicts a fresh notice
		after := fx.mustCounter(t, u, "digest")
		if after.ID != x.ID || after.Folded != 2 || !after.CreatedAt.Equal(x.CreatedAt) {
			t.Fatalf("after a fresh fold = %+v, want folded 2 and the original age %v", after, x.CreatedAt)
		}
		fx.exec(t, `UPDATE slack_deferred_items SET folded = 0, created_at = now() - interval '3 days' WHERE id = $1`, x.ID)
		fx.deferRoute(t, u, "digest", "extra:2")
		zero := fx.mustCounter(t, u, "digest")
		if zero.ID != x.ID || zero.Folded != 1 || time.Since(zero.CreatedAt) > time.Hour {
			t.Fatalf("a counter at zero after a fold = %+v, want folded 1 with the fresh fold's age, not 3 days", zero)
		}
	})

	t.Run("one fold evicting victims of mixed age counts only the live one, with its age", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		ids := fx.seed(t, u, "digest", 202, "seed")
		fx.setCreatedAt(t, ids[0], "8 days") // evicted but not counted
		fx.setCreatedAt(t, ids[1], "6 days") // evicted and counted
		n, err := fx.q.RepairSlackDeferredBound(fx.ctx, u)
		if err != nil || n != 2 {
			t.Fatalf("RepairSlackDeferredBound = %d (%v), want 2 rows folded", n, err)
		}
		for _, id := range ids[:2] {
			if fx.exists(t, id) {
				t.Fatalf("victim %v must be evicted", id)
			}
		}
		c := fx.mustCounter(t, u, "digest")
		if c.Folded != 1 {
			t.Fatalf("counter = %+v, want folded 1 (the 8-day victim is not counted)", c)
		}
		if age := time.Since(c.CreatedAt); age < 6*24*time.Hour-time.Hour || age > 6*24*time.Hour+time.Hour {
			t.Fatalf("counter age = %v, want about 6 days (the counted victim's), not the 8-day one's", age)
		}
	})

	t.Run("an eviction whose only victims are older than 7 days counts nothing", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		ids := fx.seed(t, u, "digest", 200, "seed")
		fx.setCreatedAt(t, ids[0], "8 days")
		fx.deferRoute(t, u, "digest", "extra:0")
		if fx.exists(t, ids[0]) {
			t.Fatal("the expired notice must still be evicted")
		}
		if _, ok := fx.counter(t, u, "digest"); ok {
			t.Fatal("an eviction of only expired notices must insert no counter")
		}
		// An existing counter is left exactly as it is.
		fx.plantCounter(t, u, "digest", 2, time.Hour)
		before := fx.mustCounter(t, u, "digest")
		fx.setCreatedAt(t, ids[1], "9 days")
		fx.deferRoute(t, u, "digest", "extra:1")
		if fx.exists(t, ids[1]) {
			t.Fatal("the second expired notice must be evicted")
		}
		after := fx.mustCounter(t, u, "digest")
		if after != before {
			t.Fatalf("counter after an all-expired eviction = %+v, want unchanged %+v", after, before)
		}
	})

	t.Run("quiet counters keep the M1 behaviour", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		ids := fx.seed(t, u, "quiet", 200, "seed")
		fx.setCreatedAt(t, ids[0], "8 days") // a quiet victim older than 7 days is still counted
		fx.deferRoute(t, u, "quiet", "extra:0")
		x := fx.mustCounter(t, u, "quiet")
		if x.Folded != 1 || time.Since(x.CreatedAt) > time.Hour {
			t.Fatalf("quiet counter = %+v, want folded 1 created now (not the victim's age)", x)
		}
		fx.deferRoute(t, u, "quiet", "extra:1")
		after := fx.mustCounter(t, u, "quiet")
		if after.ID != x.ID || after.Folded != 2 || !after.CreatedAt.Equal(x.CreatedAt) {
			t.Fatalf("quiet counter after a second fold = %+v, want folded 2 and created_at untouched (%v)", after, x.CreatedAt)
		}
		// A quiet counter is not subject to the 7-day expiry arm of the sweep for a deliverable owner.
		fx.setCreatedAt(t, x.ID, "8 days")
		if n := fx.sweep(t, true, 100); n != 0 || !fx.exists(t, x.ID) {
			t.Fatalf("sweep deleted n=%d, exists=%v: a deliverable owner's quiet counter must stay", n, fx.exists(t, x.ID))
		}
	})
}

// Claim time is the retention boundary: a digest claim owns only notices under 7 days old, and a
// notice it owns is never expired afterwards, while a released one that crossed 7 days is swept.
func TestSlackDigestClaimTimeBoundaryLiveDB(t *testing.T) {
	t.Run("a notice owned at 6d23h survives crossing 7 days while owned", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		item := fx.deferRoute(t, u, "digest", "notice:1").ID
		fx.setCreatedAt(t, item, "6 days 23 hours")
		claim := fx.claimDigest(t, u, "2026-12-01")
		if len(claim.OwnedIds) != 1 || claim.OwnedIds[0] != item {
			t.Fatalf("claim owns %v, want the 6d23h notice", claim.OwnedIds)
		}
		fx.setCreatedAt(t, item, "8 days")
		if _, ok := fx.renderedIDs(t, claim.ClaimID)[item]; !ok {
			t.Fatal("the owned notice must still be listed for its claim after crossing 7 days")
		}
		if n := fx.sweep(t, true, 100); n != 0 || !fx.exists(t, item) {
			t.Fatalf("sweep deleted n=%d (exists=%v): an owned notice is never expired", n, fx.exists(t, item))
		}
		fx.start(t, claim.ClaimID, nil, 0)
		res, err := fx.q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: claim.ClaimID, Boot: fx.boot})
		if err != nil || res.Fenced != 1 || res.Consumed != 1 || !fx.consumed(t, item) {
			t.Fatalf("finish posted = %+v (%v), consumed=%v, want the owned notice consumed", res, err, fx.consumed(t, item))
		}
	})

	t.Run("a released notice that crossed 7 days is not owned by the next claim and is swept", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		item := fx.deferRoute(t, u, "digest", "notice:1").ID
		fx.setCreatedAt(t, item, "6 days 23 hours")
		claim := fx.claimDigest(t, u, "2026-12-01")
		if len(claim.OwnedIds) != 1 {
			t.Fatalf("claim owns %v, want the notice", claim.OwnedIds)
		}
		fx.setCreatedAt(t, item, "7 days 1 minute")
		res, err := fx.q.FinishSlackSendSkipped(fx.ctx, store.FinishSlackSendSkippedParams{State: "skipped_late", ID: claim.ClaimID, Boot: fx.boot, Release: true})
		if err != nil || res.Fenced != 1 || res.Released != 1 {
			t.Fatalf("release = %+v (%v)", res, err)
		}
		next := fx.claimDigest(t, u, "2026-12-02")
		if len(next.OwnedIds) != 0 {
			t.Fatalf("the next claim owns %v, want none: the notice is past 7 days at claim time", next.OwnedIds)
		}
		if n := fx.sweep(t, false, 100); n != 1 || fx.exists(t, item) {
			t.Fatalf("sweep deleted n=%d (exists=%v), want the released expired notice deleted", n, fx.exists(t, item))
		}
	})

	t.Run("the claim boundary is a digest rule; a quiet flush still owns an old row", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		digest := fx.deferRoute(t, u, "digest", "notice:1").ID
		fx.setCreatedAt(t, digest, "7 days 1 minute")
		quiet := fx.deferRoute(t, u, "quiet", "notice:2").ID
		fx.setCreatedAt(t, quiet, "8 days")
		claim := fx.claim(t, u, "slot", time.Now().Add(time.Hour))
		if len(claim.OwnedIds) != 1 || claim.OwnedIds[0] != quiet {
			t.Fatalf("quiet flush owns %v, want the 8-day-old quiet row", claim.OwnedIds)
		}
		// The unowned expired digest notice is swept whoever the owner is (deliverable here).
		if n := fx.sweep(t, false, 100); n != 1 || fx.exists(t, digest) || !fx.exists(t, quiet) {
			t.Fatalf("sweep n=%d: want only the expired digest notice deleted (digest exists=%v, owned quiet exists=%v)", n, fx.exists(t, digest), fx.exists(t, quiet))
		}
	})
}

// include_overflow=false removes overflow rows from the sweep's candidates before the LIMIT, so
// counters neither die early nor use up the batch.
func TestSlackDigestSweepIncludeOverflowLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	undeliverable := func() uuid.UUID {
		u := fx.user(t)
		fx.exec(t, `UPDATE users SET slack_notify = false WHERE id = $1`, u)
		return u
	}
	// Three undeliverable owners with a quiet counter older than 7 days: the oldest rows in the table.
	var counters []uuid.UUID
	for i := 0; i < 3; i++ {
		counters = append(counters, fx.plantCounter(t, undeliverable(), "quiet", 3, 9*24*time.Hour+time.Duration(i)*time.Minute))
	}
	// A deliverable owner: an expired digest counter, an expired unowned digest notice and a fresh quiet counter.
	d := fx.user(t)
	digestCounter := fx.plantCounter(t, d, "digest", 2, 8*24*time.Hour)
	digestNotice := fx.deferRoute(t, d, "digest", "notice:1").ID
	fx.setCreatedAt(t, digestNotice, "8 days")
	freshQuiet := fx.plantCounter(t, d, "quiet", 4, time.Hour)
	// An expired outcome row of an undeliverable owner, newer than every counter.
	e := undeliverable()
	expired := fx.deferRoute(t, e, "quiet", "terminal:1").ID
	fx.setCreatedAt(t, expired, "8 days 12 hours")

	// A batch of one with include_overflow=false: the counters are not candidates, so the oldest
	// REAL candidate is deleted (a filter applied after the LIMIT would delete nothing here).
	if n := fx.sweep(t, false, 1); n != 1 {
		t.Fatalf("batch of one deleted %d rows, want 1: overflow rows must not use up the LIMIT", n)
	}
	if n := fx.sweep(t, false, 100); n != 1 {
		t.Fatalf("second ungated pass deleted %d rows, want the remaining one", n)
	}
	if fx.exists(t, digestNotice) || fx.exists(t, expired) {
		t.Fatalf("the expired digest notice (exists=%v) and the expired outcome row (exists=%v) must be gone", fx.exists(t, digestNotice), fx.exists(t, expired))
	}
	for _, c := range append(append([]uuid.UUID{}, counters...), digestCounter, freshQuiet) {
		if !fx.exists(t, c) {
			t.Fatalf("an ungated sweep deleted overflow row %v", c)
		}
	}
	// The gated pass deletes the expired counters and keeps the fresh quiet one.
	if n := fx.sweep(t, true, 100); n != 4 {
		t.Fatalf("gated pass deleted %d rows, want the 3 undeliverable quiet counters and the expired digest counter", n)
	}
	for _, c := range append(append([]uuid.UUID{}, counters...), digestCounter) {
		if fx.exists(t, c) {
			t.Fatalf("expired counter %v survived the gated sweep", c)
		}
	}
	if !fx.exists(t, freshQuiet) {
		t.Fatal("the fresh quiet counter of a deliverable owner must stay")
	}
}

// Recovery subtracts from the counter the send read; a claim written before overflow_item_id
// existed targets the owner's current counter, and two reports for one counter are summed.
func TestSlackDigestRecoveryTargetsLiveDB(t *testing.T) {
	t.Run("a legacy claim and an id-bound claim sum on one counter", func(t *testing.T) {
		fx := newQuietFx(t)
		u, other := fx.user(t), fx.user(t)
		counter := fx.plantCounter(t, u, "quiet", 10, time.Hour)
		fx.plantCounter(t, other, "quiet", 10, time.Hour)
		old := uuid.New()
		fx.sendRow(t, u, "quiet_flush", "legacy", "sending", old, 3, nil)
		fx.sendRow(t, u, "quiet_flush", "bound", "sending", old, 4, counter)
		res, err := fx.q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600})
		if err != nil || res.Ambiguous != 2 {
			t.Fatalf("recover = %+v (%v), want two ambiguous", res, err)
		}
		if got := fx.folded(t, u, "quiet"); got != 3 {
			t.Fatalf("counter = %d, want 10 - 3 - 4 = 3 after one recovery", got)
		}
		if got := fx.folded(t, other, "quiet"); got != 10 {
			t.Fatalf("another owner's counter = %d, want 10 untouched", got)
		}
	})

	t.Run("a legacy digest claim with no live counter changes nothing", func(t *testing.T) {
		fx := newQuietFx(t)
		u := fx.user(t)
		quietCounter := fx.plantCounter(t, u, "quiet", 6, time.Hour)
		fx.sendRow(t, u, "digest", "legacy", "sending", uuid.New(), 5, nil)
		if _, err := fx.q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600}); err != nil {
			t.Fatalf("recover: %v", err)
		}
		if _, ok := fx.counter(t, u, "digest"); ok {
			t.Fatal("recovery created a digest counter")
		}
		if got := fx.mustCounter(t, u, "quiet"); got.ID != quietCounter || got.Folded != 6 {
			t.Fatalf("the quiet counter = %+v, want untouched (a digest send never targets the quiet route)", got)
		}
	})
}

// A wrong overflow_item_id (another owner's row, or the other route's) changes nothing on finish
// and recovery; the right id subtracts.
func TestSlackDigestOverflowIDBindingLiveDB(t *testing.T) {
	setup := func(t *testing.T) (fx *quietFx, a, b uuid.UUID, bDigest, aQuiet, aDigest uuid.UUID) {
		fx = newQuietFx(t)
		a, b = fx.user(t), fx.user(t)
		bDigest = fx.plantCounter(t, b, "digest", 5, time.Hour)
		aQuiet = fx.plantCounter(t, a, "quiet", 6, time.Hour)
		aDigest = fx.plantCounter(t, a, "digest", 7, time.Hour)
		return
	}

	t.Run("finish", func(t *testing.T) {
		fx, a, b, bDigest, aQuiet, aDigest := setup(t)
		finish := func(slot string, item uuid.UUID, ambiguous bool) {
			t.Helper()
			claim := fx.claimDigest(t, a, slot)
			n, err := fx.q.MarkSlackSendStarted(fx.ctx, store.MarkSlackSendStartedParams{ID: claim.ClaimID, Boot: fx.boot, OverflowReported: 2, OverflowItemID: quietUUID(item)})
			if err != nil || n != 1 {
				t.Fatalf("start %s: n=%d err=%v", slot, n, err)
			}
			if ambiguous {
				_, err = fx.q.FinishSlackSendAmbiguous(fx.ctx, store.FinishSlackSendAmbiguousParams{ID: claim.ClaimID, Boot: fx.boot})
			} else {
				_, err = fx.q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: claim.ClaimID, Boot: fx.boot})
			}
			if err != nil {
				t.Fatalf("finish %s: %v", slot, err)
			}
		}
		unchanged := func(what string) {
			t.Helper()
			if fx.folded(t, b, "digest") != 5 || fx.folded(t, a, "quiet") != 6 || fx.folded(t, a, "digest") != 7 {
				t.Fatalf("%s: counters b/digest=%d a/quiet=%d a/digest=%d, want 5/6/7 unchanged", what,
					fx.folded(t, b, "digest"), fx.folded(t, a, "quiet"), fx.folded(t, a, "digest"))
			}
		}
		finish("2026-12-01", bDigest, false) // another owner's counter
		unchanged("posted with another owner's counter id")
		finish("2026-12-02", aQuiet, false) // the other route's counter
		unchanged("posted with the quiet counter id on a digest send")
		finish("2026-12-03", bDigest, true)
		unchanged("ambiguous with another owner's counter id")
		finish("2026-12-04", aQuiet, true)
		unchanged("ambiguous with the other route's counter id")
		finish("2026-12-05", aDigest, false) // the right id subtracts
		if got := fx.folded(t, a, "digest"); got != 5 {
			t.Fatalf("the right id left %d, want 7 - 2 = 5", got)
		}
		if fx.folded(t, b, "digest") != 5 || fx.folded(t, a, "quiet") != 6 {
			t.Fatal("the right id also changed another counter")
		}
	})

	t.Run("recover", func(t *testing.T) {
		fx, a, b, bDigest, aQuiet, aDigest := setup(t)
		old := uuid.New()
		fx.sendRow(t, a, "digest", "x", "sending", old, 2, bDigest)
		fx.sendRow(t, a, "digest", "y", "sending", old, 2, aQuiet)
		res, err := fx.q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600})
		if err != nil || res.Ambiguous != 2 {
			t.Fatalf("recover = %+v (%v), want two ambiguous", res, err)
		}
		if fx.folded(t, b, "digest") != 5 || fx.folded(t, a, "quiet") != 6 || fx.folded(t, a, "digest") != 7 {
			t.Fatalf("counters b/digest=%d a/quiet=%d a/digest=%d, want 5/6/7 unchanged", fx.folded(t, b, "digest"), fx.folded(t, a, "quiet"), fx.folded(t, a, "digest"))
		}
		fx.sendRow(t, a, "digest", "z", "sending", old, 2, aDigest)
		if _, err := fx.q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600}); err != nil {
			t.Fatalf("recover: %v", err)
		}
		if got := fx.folded(t, a, "digest"); got != 5 {
			t.Fatalf("the right id left %d, want 7 - 2 = 5", got)
		}
	})
}

var digestSeq atomic.Int64

// repo inserts a forge connection and one repo for the owner.
func (fx *quietFx) repo(t *testing.T, owner uuid.UUID, path string) uuid.UUID {
	t.Helper()
	conn, repo := uuid.New(), uuid.New()
	fx.exec(t, `INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, conn, owner, []byte{0x1})
	fx.exec(t, `INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		VALUES ($1, $2, $3, $4, 'https://forge.e2e/x', 'main', true)`, repo, conn, 8_000_000+digestSeq.Add(1), path)
	return repo
}

func TestSlackDigestFinishedRunsLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u, other := fx.user(t), fx.user(t)
	repo := fx.repo(t, u, "grp/finished")
	otherRepo := fx.repo(t, other, "grp/other")
	after := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	upto := after.Add(time.Hour)
	iid := int64(1000)
	insert := func(owner, repoID uuid.UUID, kind, status string, finished any, statusSince time.Time) uuid.UUID {
		t.Helper()
		iid++
		id := uuid.New()
		var rid, issue any
		if kind != "chat" {
			rid, issue = repoID, iid
		}
		fx.exec(t, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, kind, status, finished_at, status_since)
			VALUES ($1, $2, $3, $4, $5, 'd', $6, $7, $8, $9)`, id, owner, rid, issue, "title "+status, kind, status, finished, statusSince)
		return id
	}
	in1 := insert(u, repo, "issue", "completed", after.Add(10*time.Minute), after.Add(10*time.Minute))
	in2 := insert(u, repo, "issue", "failed", after.Add(20*time.Minute), after.Add(20*time.Minute))
	in3 := insert(u, repo, "issue", "cancelled", after.Add(30*time.Minute), after.Add(30*time.Minute))
	atUpto := insert(u, repo, "issue", "completed", upto, upto)
	atAfter := insert(u, repo, "issue", "completed", after, after)
	before := insert(u, repo, "issue", "completed", after.Add(-time.Minute), after.Add(-time.Minute))
	late := insert(u, repo, "issue", "completed", upto.Add(time.Minute), upto.Add(time.Minute))
	nullFinished := insert(u, repo, "issue", "failed", nil, after.Add(15*time.Minute)) // a terminal row with NULL finished_at
	running := insert(u, repo, "issue", "running", nil, after.Add(15*time.Minute))
	chat := insert(u, repo, "chat", "completed", after.Add(25*time.Minute), after.Add(25*time.Minute))
	second := insert(other, otherRepo, "issue", "completed", after.Add(12*time.Minute), after.Add(12*time.Minute))

	params := store.ListSlackDigestFinishedRunsParams{UserID: u, After: quietTS(after), Upto: quietTS(upto)}
	rows, err := fx.q.ListSlackDigestFinishedRuns(fx.ctx, params)
	if err != nil {
		t.Fatalf("ListSlackDigestFinishedRuns: %v", err)
	}
	want := []uuid.UUID{atUpto, in3, in2, in1} // newest first, (after, upto]
	var got []uuid.UUID
	for _, r := range rows {
		got = append(got, r.ID)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("finished runs = %v, want %v (excluded: at-after %v, before %v, late %v, NULL finished_at %v, running %v, chat %v, second owner %v)",
			got, want, atAfter, before, late, nullFinished, running, chat, second)
	}
	if rows[0].RepoPath.String != "grp/finished" || rows[0].Kind != "issue" || rows[1].Status != "cancelled" || !rows[0].EndedAt.Time.Equal(upto) {
		t.Fatalf("row fields = %+v / %+v", rows[0], rows[1])
	}
	count, err := fx.q.CountSlackDigestFinishedRuns(fx.ctx, store.CountSlackDigestFinishedRunsParams(params))
	if err != nil || count != 4 {
		t.Fatalf("CountSlackDigestFinishedRuns = %d (%v), want 4", count, err)
	}

	// The page shows 11 and the count is capped at 1000: 1001 further terminal rows for a third owner.
	big := fx.user(t)
	bigRepo := fx.repo(t, big, "grp/big")
	fx.exec(t, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, kind, status, finished_at, status_since)
		SELECT gen_random_uuid(), $1, $3, i, 't', 'd', 'issue', 'completed', $2::timestamptz + make_interval(secs => i), $2::timestamptz + make_interval(secs => i)
		FROM generate_series(1, 1001) i`, big, after, bigRepo)
	bigParams := store.ListSlackDigestFinishedRunsParams{UserID: big, After: quietTS(after), Upto: quietTS(upto)}
	page, err := fx.q.ListSlackDigestFinishedRuns(fx.ctx, bigParams)
	if err != nil || len(page) != 11 {
		t.Fatalf("page = %d rows (%v), want 11", len(page), err)
	}
	if !page[0].EndedAt.Time.After(page[10].EndedAt.Time) {
		t.Fatal("the page is not newest first")
	}
	count, err = fx.q.CountSlackDigestFinishedRuns(fx.ctx, store.CountSlackDigestFinishedRunsParams(bigParams))
	if err != nil || count != 1000 {
		t.Fatalf("capped count = %d (%v), want 1000", count, err)
	}
	if cutoff, err := fx.q.GetSlackDigestCutoff(fx.ctx, u); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cutoff with no posted digest = %v (%v), want pgx.ErrNoRows", cutoff, err)
	}
}

func TestSlackDigestScheduleFiresLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u, other := fx.user(t), fx.user(t)
	repo := fx.repo(t, u, "grp/sched")
	otherRepo := fx.repo(t, other, "grp/othersched")
	after := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	upto := after.Add(time.Hour)
	fire := func(at time.Time) []byte {
		return []byte(fmt.Sprintf(`{"fired_at":%q,"matched":1,"capped":false,"started":[],"skips":[]}`, at.Format(time.RFC3339Nano)))
	}
	insert := func(owner, repoID uuid.UUID, enabled bool, lastFire []byte, slug any) uuid.UUID {
		t.Helper()
		id := uuid.New()
		fx.exec(t, `INSERT INTO run_schedules (id, user_id, repo_id, target, prompt, timing, cron_expr, enabled, last_fire, catalog_slug)
			VALUES ($1, $2, $3, 'prompt', 'a secret prompt text', 'recurring', '0 0 * * *', $4, $5, $6)`, id, owner, repoID, enabled, lastFire, slug)
		return id
	}
	inWindow := insert(u, repo, true, fire(after.Add(10*time.Minute)), "nightly-thing")
	held := insert(u, repo, true, fire(after.Add(20*time.Minute)), nil) // last_fire set, last_fired_at unchanged (NULL)
	atUpto := insert(u, repo, true, fire(upto), nil)
	atAfter := insert(u, repo, true, fire(after), nil)
	tooEarly := insert(u, repo, true, fire(after.Add(-time.Minute)), nil)
	tooLate := insert(u, repo, true, fire(upto.Add(time.Minute)), nil)
	disabled := insert(u, repo, false, fire(after.Add(15*time.Minute)), nil)
	neverFired := insert(u, repo, true, nil, nil)
	second := insert(other, otherRepo, true, fire(after.Add(12*time.Minute)), nil)
	if quietScalar[bool](t, fx, `SELECT last_fired_at IS NOT NULL FROM run_schedules WHERE id = $1`, held) {
		t.Fatal("the held fire fixture must have last_fired_at unchanged")
	}

	rows, err := fx.q.ListSlackDigestScheduleFires(fx.ctx, store.ListSlackDigestScheduleFiresParams{UserID: u, After: quietTS(after), Upto: quietTS(upto)})
	if err != nil {
		t.Fatalf("ListSlackDigestScheduleFires: %v", err)
	}
	var got []uuid.UUID
	for _, r := range rows {
		got = append(got, r.ID)
	}
	want := []uuid.UUID{inWindow, held, atUpto} // oldest fire first, (after, upto]
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("schedule fires = %v, want %v (excluded: at-after %v, too early %v, too late %v, disabled %v, never fired %v, second owner %v)",
			got, want, atAfter, tooEarly, tooLate, disabled, neverFired, second)
	}
	if rows[0].CatalogSlug.String != "nightly-thing" || rows[0].Target != "prompt" || rows[0].RepoPath != "grp/sched" || !strings.Contains(string(rows[0].LastFire), "fired_at") {
		t.Fatalf("row fields = %+v", rows[0])
	}
	if strings.Contains(fmt.Sprintf("%+v", rows[0]), "secret prompt") {
		t.Fatal("the schedule's prompt must never be returned")
	}
}

func TestSlackDigestMigrationRoundTripLiveDB(t *testing.T) {
	adminDSN := os.Getenv("UZI_TEST_DATABASE_URL")
	if adminDSN == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	version := digestMigrationVersion(t)
	dsn := quietScratchDB(t, adminDSN)
	if err := store.MigrateTo(ctx, dsn, version-1); err != nil {
		t.Fatalf("MigrateTo(%d): %v", version-1, err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()

	// A stray digest_only row (the M1 API refused it, the #4849 CHECK admits it) and a plain row.
	stray, plain := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{stray, plain} {
		mustExec(ctx, t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, id, id.String()+"@e2e")
	}
	mustExec(ctx, t, pool, `INSERT INTO slack_notify_prefs (user_id, automation, progress) VALUES ($1, 'digest_only', 'card_only')`, stray)
	mustExec(ctx, t, pool, `INSERT INTO slack_notify_prefs (user_id, health) VALUES ($1, 'card_only')`, plain)

	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	present := func(want bool, when string) {
		t.Helper()
		w := 0
		if want {
			w = 1
		}
		for _, c := range []struct{ table, column string }{
			{"slack_notify_prefs", "digest_at"}, {"slack_notify_prefs", "digest_set_at"}, {"slack_scheduled_sends", "overflow_item_id"},
		} {
			if n := count(`SELECT count(*) FROM information_schema.columns WHERE table_name = $1 AND column_name = $2`, c.table, c.column); n != w {
				t.Errorf("%s: column %s.%s present=%d, want %d", when, c.table, c.column, n, w)
			}
		}
		for _, c := range []string{"slack_notify_prefs_digest_at_range_check", "slack_notify_prefs_digest_only_check"} {
			if n := count(`SELECT count(*) FROM pg_constraint WHERE conname = $1`, c); n != w {
				t.Errorf("%s: constraint %s present=%d, want %d", when, c, n, w)
			}
		}
		if n := count(`SELECT count(*) FROM pg_indexes WHERE indexname = 'slack_notify_prefs_digest_idx'`); n != w {
			t.Errorf("%s: index slack_notify_prefs_digest_idx present=%d, want %d", when, n, w)
		}
	}
	present(false, "before Up")

	if err := store.MigrateTo(ctx, dsn, version); err != nil {
		t.Fatalf("Up: %v", err)
	}
	present(true, "after Up")
	var automation, progress string
	if err := pool.QueryRow(ctx, `SELECT automation, progress FROM slack_notify_prefs WHERE user_id = $1`, stray).Scan(&automation, &progress); err != nil ||
		automation != "ping" || progress != "card_only" {
		t.Fatalf("stray digest_only row after Up = %q/%q (%v), want automation ping with the rest kept", automation, progress, err)
	}
	var digestAt pgtype.Time
	var setAt pgtype.Timestamptz
	if err := pool.QueryRow(ctx, `SELECT digest_at, digest_set_at FROM slack_notify_prefs WHERE user_id = $1`, plain).Scan(&digestAt, &setAt); err != nil || digestAt.Valid || setAt.Valid {
		t.Fatalf("existing row digest columns = %v/%v (%v), want NULL/NULL", digestAt, setAt, err)
	}

	// The CHECKs refuse an unpaired Digest only and a non-minute or out-of-range digest time.
	_, err = pool.Exec(ctx, `UPDATE slack_notify_prefs SET automation = 'digest_only' WHERE user_id = $1`, plain)
	quietSQLState(t, "digest_only without digest_at", err, "23514", "slack_notify_prefs_digest_only_check")
	_, err = pool.Exec(ctx, `UPDATE slack_notify_prefs SET digest_at = time '08:30:15' WHERE user_id = $1`, plain)
	quietSQLState(t, "digest_at with seconds", err, "23514", "slack_notify_prefs_digest_at_range_check")
	_, err = pool.Exec(ctx, `UPDATE slack_notify_prefs SET digest_at = time '24:00' WHERE user_id = $1`, plain)
	quietSQLState(t, "digest_at 24:00", err, "23514", "slack_notify_prefs_digest_at_range_check")
	if _, err = pool.Exec(ctx, `UPDATE slack_notify_prefs SET automation = 'digest_only', digest_at = time '08:30' WHERE user_id = $1`, plain); err != nil {
		t.Fatalf("a paired digest_only must be admitted: %v", err)
	}
	var def string
	if err := pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'slack_notify_prefs_digest_idx'`).Scan(&def); err != nil ||
		!strings.Contains(def, "(user_id)") || !strings.Contains(def, "digest_at IS NOT NULL") {
		t.Fatalf("digest index = %q (%v), want a partial (user_id) index on digest_at IS NOT NULL", def, err)
	}

	// Down: Digest only becomes Ping, unconsumed digest rows go, consumed and quiet rows stay.
	digestRow, consumedDigest, quietRow := uuid.New(), uuid.New(), uuid.New()
	for _, r := range []struct {
		id       uuid.UUID
		key      string
		route    string
		consumed bool
	}{{digestRow, "notif:1", "digest", false}, {consumedDigest, "notif:2", "digest", true}, {quietRow, "notif:3", "quiet", false}} {
		mustExec(ctx, t, pool, `INSERT INTO slack_deferred_items (id, user_id, class, item_key, route, kind, consumed_at)
			VALUES ($1, $2, 'automation', $3, $4, 'k', CASE WHEN $5 THEN now() END)`, r.id, plain, r.key, r.route, r.consumed)
	}
	if err := store.MigrateDownTo(ctx, dsn, version-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	present(false, "after Down")
	if err := pool.QueryRow(ctx, `SELECT automation FROM slack_notify_prefs WHERE user_id = $1`, plain).Scan(&automation); err != nil || automation != "ping" {
		t.Fatalf("digest_only row after Down = %q (%v), want ping", automation, err)
	}
	for id, wantKept := range map[uuid.UUID]bool{digestRow: false, consumedDigest: true, quietRow: true} {
		if got := count(`SELECT count(*) FROM slack_deferred_items WHERE id = $1`, id) == 1; got != wantKept {
			t.Errorf("deferred row %v kept=%v after Down, want %v", id, got, wantKept)
		}
	}
	if err := store.MigrateTo(ctx, dsn, version); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	present(true, "after Up again")
}

func TestSlackDigestPrefsUpsertLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	at := func(h, m int) pgtype.Time { return quietTime(h, m) }
	upsert := func(p store.UpsertSlackNotifyPrefsParams) (store.SlackNotifyPref, error) {
		p.UserID = u
		return q.UpsertSlackNotifyPrefs(fx.ctx, p)
	}

	// Digest only and the digest time in one call.
	row, err := upsert(store.UpsertSlackNotifyPrefsParams{Automation: quietTxt("digest_only"), SetDigest: true, DigestAt: at(8, 30)})
	if err != nil || row.Automation != "digest_only" || row.DigestAt != at(8, 30) || !row.DigestSetAt.Valid {
		t.Fatalf("digest_only + 08:30 = %+v (%v), want both written and digest_set_at stamped", row, err)
	}
	stamp := row.DigestSetAt.Time

	// Another field alone, or the same value again, keeps the stamp.
	row, err = upsert(store.UpsertSlackNotifyPrefsParams{Health: quietTxt("card_only")})
	if err != nil || row.DigestAt != at(8, 30) || !row.DigestSetAt.Time.Equal(stamp) || row.Automation != "digest_only" {
		t.Fatalf("an unrelated write = %+v (%v), want digest and stamp untouched", row, err)
	}
	row, err = upsert(store.UpsertSlackNotifyPrefsParams{SetDigest: true, DigestAt: at(8, 30)})
	if err != nil || !row.DigestSetAt.Time.Equal(stamp) {
		t.Fatalf("the same digest time again = %+v (%v), want the stamp unchanged (%v)", row, err, stamp)
	}
	// A different time moves the stamp.
	row, err = upsert(store.UpsertSlackNotifyPrefsParams{SetDigest: true, DigestAt: at(9, 0)})
	if err != nil || row.DigestAt != at(9, 0) || !row.DigestSetAt.Time.After(stamp) {
		t.Fatalf("a changed digest time = %+v (%v), want 09:00 and a newer stamp than %v", row, err, stamp)
	}

	// Clearing the digest while digest_only stays is refused; the call that also moves automation to ping is fine.
	_, err = upsert(store.UpsertSlackNotifyPrefsParams{SetDigest: true})
	quietSQLState(t, "clear the digest under digest_only", err, "23514", "slack_notify_prefs_digest_only_check")
	row, err = upsert(store.UpsertSlackNotifyPrefsParams{Automation: quietTxt("ping"), SetDigest: true})
	if err != nil || row.Automation != "ping" || row.DigestAt.Valid || row.DigestSetAt.Valid {
		t.Fatalf("clear + ping = %+v (%v), want automation ping, digest_at and digest_set_at NULL", row, err)
	}
	// Digest only alone with no stored digest is refused by the table CHECK, on the insert and the conflict path.
	_, err = upsert(store.UpsertSlackNotifyPrefsParams{Automation: quietTxt("digest_only")})
	quietSQLState(t, "digest_only alone (existing row)", err, "23514", "slack_notify_prefs_digest_only_check")
	fresh := fx.user(t)
	_, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: fresh, Automation: quietTxt("digest_only")})
	quietSQLState(t, "digest_only alone (new row)", err, "23514", "slack_notify_prefs_digest_only_check")
	// A seconds value is refused by the range CHECK.
	_, err = upsert(store.UpsertSlackNotifyPrefsParams{SetDigest: true, DigestAt: pgtype.Time{Microseconds: (8*3600 + 30*60 + 15) * 1_000_000, Valid: true}})
	quietSQLState(t, "digest time with seconds", err, "23514", "slack_notify_prefs_digest_at_range_check")

	// The notifier's context read carries both columns.
	row, err = upsert(store.UpsertSlackNotifyPrefsParams{SetDigest: true, DigestAt: at(7, 15)})
	if err != nil {
		t.Fatalf("set digest: %v", err)
	}
	ctxRow, err := q.GetSlackNotifyContext(fx.ctx, u)
	if err != nil || ctxRow.DigestAt != at(7, 15) || !ctxRow.DigestSetAt.Time.Equal(row.DigestSetAt.Time) {
		t.Fatalf("context = %+v (%v), want digest_at 07:15 and the same stamp", ctxRow, err)
	}
	// A first write that sets the digest on a brand-new row stamps it too.
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: fresh, SetDigest: true, DigestAt: at(6, 0)})
	if err != nil || !row.DigestSetAt.Valid {
		t.Fatalf("a new row with a digest = %+v (%v), want digest_set_at stamped", row, err)
	}
	// With no prefs row the context has no digest.
	bare := fx.user(t)
	if c, err := q.GetSlackNotifyContext(fx.ctx, bare); err != nil || c.DigestAt.Valid || c.DigestSetAt.Valid {
		t.Fatalf("default context = %+v (%v), want no digest", c, err)
	}
}

func TestSlackDigestOwnersLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	slotOffset := func(days int) string {
		return quietScalar[string](t, fx, `SELECT to_char((now() AT TIME ZONE 'UTC')::date + $1::int, 'YYYY-MM-DD')`, days)
	}
	withDigest := func(u uuid.UUID, h int) {
		fx.exec(t, `INSERT INTO slack_notify_prefs (user_id, digest_at, digest_set_at, quiet_start, quiet_end)
			VALUES ($1, make_time($2, 30, 0), now(), time '22:00', time '07:00')`, u, h)
	}
	const owners = 5
	var mine []uuid.UUID
	for i := 0; i < owners; i++ {
		u := fx.user(t)
		withDigest(u, 6+i)
		mine = append(mine, u)
	}
	isMine := map[uuid.UUID]bool{}
	for _, u := range mine {
		isMine[u] = true
	}
	// Owners that are not deliverable never come back, whatever their digest time.
	for _, set := range []string{
		`UPDATE users SET slack_notify = false WHERE id = $1`,
		`UPDATE users SET is_active = false WHERE id = $1`,
		`UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`,
		`UPDATE users SET slack_resolved_id = NULL WHERE id = $1`,
	} {
		u := fx.user(t)
		withDigest(u, 12)
		fx.exec(t, set, u)
		isMine[u] = false
	}
	// A deliverable owner with no digest time is not listed.
	noDigest := fx.user(t)
	fx.exec(t, `INSERT INTO slack_notify_prefs (user_id, progress) VALUES ($1, 'card_only')`, noDigest)

	page := func(size int32) []store.ListSlackDigestOwnersRow {
		t.Helper()
		var all []store.ListSlackDigestOwnersRow
		after := uuid.Nil
		for i := 0; i < 1000; i++ {
			rows, err := q.ListSlackDigestOwners(fx.ctx, store.ListSlackDigestOwnersParams{After: after, Page: size})
			if err != nil {
				t.Fatalf("ListSlackDigestOwners(after %v, page %d): %v", after, size, err)
			}
			all = append(all, rows...)
			if len(rows) < int(size) {
				return all
			}
			after = rows[len(rows)-1].UserID
		}
		t.Fatal("paging did not terminate")
		return nil
	}
	collect := func(rows []store.ListSlackDigestOwnersRow) []uuid.UUID {
		var ids []uuid.UUID
		for _, r := range rows {
			if want, known := isMine[r.UserID]; known && !want {
				t.Fatalf("an undeliverable owner %v was listed", r.UserID)
			}
			if r.UserID == noDigest {
				t.Fatal("an owner without a digest time was listed")
			}
			if isMine[r.UserID] {
				ids = append(ids, r.UserID)
			}
		}
		return ids
	}
	byOne := collect(page(1))
	byTwo := collect(page(2))
	byAll := collect(page(500))
	if len(byAll) != owners || fmt.Sprint(byOne) != fmt.Sprint(byAll) || fmt.Sprint(byTwo) != fmt.Sprint(byAll) {
		t.Fatalf("paging disagrees: page 1 -> %v, page 2 -> %v, one page -> %v (want all %d owners, same order)", byOne, byTwo, byAll, owners)
	}
	for i := 1; i < len(byAll); i++ {
		if byAll[i-1].String() >= byAll[i].String() {
			t.Fatalf("owners not in ascending user id order: %v", byAll)
		}
	}

	// Fenced zone: only while fetched for the current resolved id with a confirmed link.
	fenced, stale := mine[0], mine[1]
	fx.exec(t, `UPDATE users SET slack_tz = 'Europe/Bucharest', slack_tz_for_id = slack_resolved_id, slack_tz_fetched_at = now() WHERE id = $1`, fenced)
	fx.exec(t, `UPDATE users SET slack_tz = 'Asia/Tokyo', slack_tz_for_id = 'UOTHER', slack_tz_fetched_at = now() WHERE id = $1`, stale)

	// Send rows: slot range, latest slot, in-flight flag, other kinds ignored.
	inflight, finished := mine[2], mine[3]
	fx.sendRow(t, inflight, "digest", slotOffset(0), "claimed", fx.boot, 0, nil)
	fx.sendRow(t, fenced, "digest", slotOffset(0), "sending", fx.boot, 0, nil)   // in flight too
	fx.sendRow(t, finished, "digest", slotOffset(-4), "posted", fx.boot, 0, nil) // before the window
	fx.sendRow(t, finished, "digest", slotOffset(-3), "posted", fx.boot, 0, nil) // first slot in the window
	fx.sendRow(t, finished, "digest", slotOffset(-1), "skipped_late", fx.boot, 0, nil)
	fx.sendRow(t, finished, "digest", slotOffset(1), "failed_definite", fx.boot, 0, nil) // last slot in the window
	fx.sendRow(t, finished, "digest", slotOffset(2), "posted", fx.boot, 0, nil)          // after the window, still the latest recorded
	fx.sendRow(t, finished, "quiet_flush", "2099-01-01T00:00:00Z", "posted", fx.boot, 0, nil)
	fx.exec(t, `UPDATE slack_scheduled_sends SET attempts = 2 WHERE user_id = $1 AND slot = $2`, finished, slotOffset(1))

	rows := map[uuid.UUID]store.ListSlackDigestOwnersRow{}
	for _, r := range page(500) {
		rows[r.UserID] = r
	}
	if r := rows[fenced]; r.FencedTz != "Europe/Bucharest" || r.DigestAt != quietTime(6, 30) || !r.DigestSetAt.Valid || r.QuietStart != quietTime(22, 0) || r.QuietEnd != quietTime(7, 0) ||
		!r.SlackResolvedID.Valid || !r.SlackLinkConfirmedAt.Valid || !r.SlackTzFetchedAt.Valid || !r.SlackTzForID.Valid {
		t.Fatalf("fenced owner row = %+v", r)
	}
	if r := rows[fenced]; !r.Inflight || fmt.Sprint(r.States) != "[sending]" {
		t.Fatalf("an owner with a sending digest row = %+v, want in flight", r)
	}
	if r := rows[stale]; r.FencedTz != "" || r.SlackTzForID.String != "UOTHER" {
		t.Fatalf("an owner whose zone was fetched for another id: fenced_tz=%q for_id=%q, want '' and UOTHER", r.FencedTz, r.SlackTzForID.String)
	}
	if r := rows[mine[4]]; r.Inflight || r.LatestSlot != "" || len(r.Slots) != 0 || len(r.States) != 0 || len(r.Attempts) != 0 {
		t.Fatalf("an owner with no digest sends = %+v, want none, not in flight, no latest slot", r)
	}
	if r := rows[inflight]; !r.Inflight || r.LatestSlot != slotOffset(0) || fmt.Sprint(r.Slots) != fmt.Sprint([]string{slotOffset(0)}) || fmt.Sprint(r.States) != "[claimed]" {
		t.Fatalf("in-flight owner = %+v", r)
	}
	r := rows[finished]
	if r.Inflight || r.LatestSlot != slotOffset(2) {
		t.Fatalf("finished owner: inflight=%v latest=%q, want false and %q (the latest recorded digest slot, even past the window)", r.Inflight, r.LatestSlot, slotOffset(2))
	}
	wantSlots := []string{slotOffset(-3), slotOffset(-1), slotOffset(1)}
	if fmt.Sprint(r.Slots) != fmt.Sprint(wantSlots) || fmt.Sprint(r.States) != "[posted skipped_late failed_definite]" || fmt.Sprint(r.Attempts) != "[1 1 2]" {
		t.Fatalf("finished owner arrays: slots=%v states=%v attempts=%v, want slots %v, the quiet_flush row and out-of-range slots left out", r.Slots, r.States, r.Attempts, wantSlots)
	}
	// A posted digest sets the cutoff to its claim time.
	cutoff, err := q.GetSlackDigestCutoff(fx.ctx, finished)
	if err != nil {
		t.Fatalf("GetSlackDigestCutoff: %v", err)
	}
	want := quietScalar[time.Time](t, fx, `SELECT max(claimed_at) FROM slack_scheduled_sends WHERE user_id = $1 AND kind = 'digest' AND state = 'posted'`, finished)
	if !cutoff.Time.Equal(want) {
		t.Fatalf("cutoff = %v, want the latest posted digest's claimed_at %v", cutoff.Time, want)
	}
}

// A notice deferred to quiet hours and again to the digest ends on the digest (latest route wins),
// and a send's ownership is released by the re-deferral.
func TestSlackDigestCrossRouteConflictLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u := fx.user(t)
	key := "notif:" + uuid.NewString()
	first, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: key, Route: "quiet", Kind: "k"})
	if err != nil || !first.Inserted {
		t.Fatalf("quiet deferral = %+v (%v)", first, err)
	}
	// A send owns the row when it is re-deferred: the re-deferral releases that ownership.
	owner := fx.sendRow(t, u, "quiet_flush", "2026-12-01T08:00:00Z", "claimed", fx.boot, 0, nil)
	fx.exec(t, `UPDATE slack_deferred_items SET summary_claim_id = $1 WHERE id = $2`, owner, first.ID)
	second, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: key, Route: "digest", Kind: "k"})
	if err != nil || second.Inserted || second.ID != first.ID {
		t.Fatalf("digest re-deferral = %+v (%v), want the same row updated", second, err)
	}
	if claim := quietScalar[pgtype.UUID](t, fx, `SELECT summary_claim_id FROM slack_deferred_items WHERE id = $1`, first.ID); claim.Valid {
		t.Fatalf("summary_claim_id after the digest re-deferral = %v, want released (NULL)", claim)
	}
	row, err := fx.q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: key})
	if err != nil || row.Route != "digest" || row.ID != first.ID {
		t.Fatalf("row after the digest re-deferral = %+v (%v), want route digest", row, err)
	}
	// And back: the latest route wins both ways.
	if _, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: key, Route: "quiet", Kind: "k"}); err != nil {
		t.Fatalf("quiet re-deferral: %v", err)
	}
	if row, _ = fx.q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: key}); row.Route != "quiet" {
		t.Fatalf("route after the second re-deferral = %q, want quiet", row.Route)
	}

	// The durable statement does the same.
	n := uuid.New()
	fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, n, u)
	durKey := "notif:" + n.String()
	if _, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: durKey, Route: "quiet", Kind: "k"}); err != nil {
		t.Fatalf("seed quiet row: %v", err)
	}
	rows, err := fx.q.DeferSlackNotificationDurable(fx.ctx, store.DeferSlackNotificationDurableParams{
		Reason: "preference_digest", NotificationID: n, UserID: u, Class: "automation", ItemKey: durKey, Route: "digest", Kind: "schedule_fired",
	})
	if err != nil || len(rows) != 1 || rows[0].Inserted {
		t.Fatalf("durable re-deferral = %+v (%v), want the existing row updated", rows, err)
	}
	if row, _ = fx.q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: durKey}); row.Route != "digest" {
		t.Fatalf("durable row route = %q, want digest", row.Route)
	}
}

// Invariant guards for the Digest-only halt route: the durable halt is settled with
// preference_digest in the statement that inserts its row, a failing insert settles nothing, and a
// settled notification is never claimed by the redeliverer.
func TestSlackDigestHaltRouteInvariantsLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u := fx.user(t)
	notification := func(withRender bool) uuid.UUID {
		id := uuid.New()
		if withRender {
			fx.exec(t, `INSERT INTO notifications (id, user_id, kind, slack_render) VALUES ($1, $2, 'schedule_error', '{"title":"t"}'::jsonb)`, id, u)
		} else {
			fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_error')`, id, u)
		}
		return id
	}
	params := func(n uuid.UUID, key string) store.DeferSlackNotificationDurableParams {
		return store.DeferSlackNotificationDurableParams{
			Reason: "preference_digest", NotificationID: n, UserID: u, Class: "automation", ItemKey: key, Route: "digest", Kind: "schedule_error",
		}
	}

	// Direct digest deferral: settled with preference_digest and the digest row inserted together.
	settled := notification(true)
	rows, err := fx.q.DeferSlackNotificationDurable(fx.ctx, params(settled, "notif:"+settled.String()))
	if err != nil || len(rows) != 1 || !rows[0].Inserted {
		t.Fatalf("digest deferral = %+v (%v), want one inserted row", rows, err)
	}
	if reason := quietScalar[string](t, fx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1 AND slack_delivered_at IS NOT NULL`, settled); reason != "preference_digest" {
		t.Fatalf("settle reason = %q, want preference_digest", reason)
	}
	if route := quietScalar[string](t, fx, `SELECT route FROM slack_deferred_items WHERE id = $1`, rows[0].ID); route != "digest" {
		t.Fatalf("deferred row route = %q, want digest", route)
	}

	// A failing insert (the reserved overflow: key space with a non-overflow class) leaves the
	// notification unsettled and writes no row: one statement, one outcome.
	failing := notification(true)
	_, err = fx.q.DeferSlackNotificationDurable(fx.ctx, params(failing, "overflow:x"))
	quietSQLState(t, "overflow key with an automation class", err, "23514", "slack_deferred_items_overflow_key_check")
	if quietScalar[bool](t, fx, `SELECT slack_delivered_at IS NOT NULL FROM notifications WHERE id = $1`, failing) {
		t.Fatal("a failed insert settled its notification")
	}
	if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = 'overflow:x'`, u); n != 0 {
		t.Fatalf("a failed insert left %d rows", n)
	}

	// The redeliverer claims the unsettled twin and never the settled one.
	claimed, err := fx.q.ClaimPendingSlackNotifications(fx.ctx, store.ClaimPendingSlackNotificationsParams{RetryAfterSecs: 0, MaxAttempts: 100, Lim: 1000})
	if err != nil {
		t.Fatalf("ClaimPendingSlackNotifications: %v", err)
	}
	var sawFailing bool
	for _, c := range claimed {
		if c.ID == settled {
			t.Fatal("the redeliverer claimed a notification already settled by the digest route")
		}
		if c.ID == failing {
			sawFailing = true
		}
	}
	if !sawFailing {
		t.Fatal("control: the unsettled twin was not claimed, so the claim query proves nothing")
	}
}

// A repeat deferral that moves a notice to another route starts it over: the failure stamps of the
// old route are cleared, so a delivery failure stamped 8 days ago cannot age a notice that was just
// re-deferred out of its next digest (DeleteExpiredSlackDeferredItems expires on first_failed_at for
// every route). A same-route repeat keeps its stamps (the M1 behaviour: a quiet row's first-failure
// age still counts). Both deferral statements share the conflict arm.
func TestSlackDigestRouteChangeFailureStampsLiveDB(t *testing.T) {
	type stamps struct {
		Attempts int32
		First    pgtype.Timestamptz
		Last     pgtype.Timestamptz
		Route    string
		Created  time.Time
	}
	statements := []struct {
		name    string
		deferFn func(t *testing.T, fx *quietFx, owner uuid.UUID, key, route string) store.DeferSlackItemRow
	}{
		{"DeferSlackItem", func(t *testing.T, fx *quietFx, owner uuid.UUID, key, route string) store.DeferSlackItemRow {
			row, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: owner, Class: "automation", ItemKey: key, Route: route, Kind: "k"})
			if err != nil {
				t.Fatalf("DeferSlackItem(%s, %s): %v", route, key, err)
			}
			return row
		}},
		{"DeferSlackNotificationDurable", func(t *testing.T, fx *quietFx, owner uuid.UUID, key, route string) store.DeferSlackItemRow {
			// A fresh unsettled notification per call: a settled one would hold instead of deferring.
			n := uuid.New()
			fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, n, owner)
			rows, err := fx.q.DeferSlackNotificationDurable(fx.ctx, store.DeferSlackNotificationDurableParams{
				Reason: "preference_" + route, NotificationID: n, UserID: owner, Class: "automation", ItemKey: key, Route: route, Kind: "k",
			})
			if err != nil || len(rows) != 1 {
				t.Fatalf("DeferSlackNotificationDurable(%s, %s) = %+v (%v), want one row", route, key, rows, err)
			}
			return store.DeferSlackItemRow{ID: rows[0].ID, Inserted: rows[0].Inserted}
		}},
	}
	for _, st := range statements {
		for _, from := range []string{"quiet", "digest"} {
			for _, to := range []string{"quiet", "digest"} {
				t.Run(fmt.Sprintf("%s %s then %s", st.name, from, to), func(t *testing.T) {
					fx := newQuietFx(t)
					u := fx.user(t)
					key := "notif:" + uuid.NewString()
					first := st.deferFn(t, fx, u, key, from)
					if !first.Inserted {
						t.Fatalf("first deferral = %+v, want an insert", first)
					}
					// A delivery failure stamped 8 days ago, two attempts.
					fx.exec(t, `UPDATE slack_deferred_items SET attempts = 2, first_failed_at = now() - interval '8 days',
						last_failed_at = now() - interval '8 days' WHERE id = $1`, first.ID)

					again := st.deferFn(t, fx, u, key, to)
					if again.Inserted || again.ID != first.ID {
						t.Fatalf("repeat deferral = %+v, want the same row %v refreshed", again, first.ID)
					}
					var got stamps
					if err := fx.pool.QueryRow(fx.ctx, `SELECT attempts, first_failed_at, last_failed_at, route, created_at
						FROM slack_deferred_items WHERE id = $1`, first.ID).Scan(&got.Attempts, &got.First, &got.Last, &got.Route, &got.Created); err != nil {
						t.Fatalf("read stamps: %v", err)
					}
					if got.Route != to || time.Since(got.Created) > time.Hour {
						t.Fatalf("row after the repeat = %+v, want route %s and a fresh created_at", got, to)
					}

					if from == to {
						// M1: the stamps stay, so the first-failure age still expires the row.
						if got.Attempts != 2 || !got.First.Valid || !got.Last.Valid || time.Since(got.First.Time) < 7*24*time.Hour {
							t.Fatalf("same-route repeat stamps = %+v, want attempts 2 and the 8-day-old failure stamps kept", got)
						}
						if n := fx.sweep(t, false, 100); n != 1 || fx.exists(t, first.ID) {
							t.Fatalf("sweep deleted n=%d (exists=%v), want the row with the 8-day first failure expired", n, fx.exists(t, first.ID))
						}
						return
					}

					if got.Attempts != 0 || got.First.Valid || got.Last.Valid {
						t.Fatalf("route-change stamps = %+v, want attempts 0 and both failure times NULL", got)
					}
					if n := fx.sweep(t, true, 100); n != 0 || !fx.exists(t, first.ID) {
						t.Fatalf("sweep deleted n=%d (exists=%v), want the re-deferred notice to survive", n, fx.exists(t, first.ID))
					}
					if to == "digest" {
						claim := fx.claimDigest(t, u, "2026-12-01")
						if len(claim.OwnedIds) != 1 || claim.OwnedIds[0] != first.ID {
							t.Fatalf("the next digest claim owns %v, want the re-deferred notice %v", claim.OwnedIds, first.ID)
						}
						if _, ok := fx.renderedIDs(t, claim.ClaimID)[first.ID]; !ok {
							t.Fatal("the next digest must render the re-deferred notice")
						}
					}
				})
			}
		}
	}
}

// DeferSlackNotificationDurable with the digest route (the Digest-only halt path) in each state the
// notifications row can be in: concurrently pruned, missing, and already settled.
func TestSlackDigestDurableBranchesLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	params := func(owner, n uuid.UUID) store.DeferSlackNotificationDurableParams {
		return store.DeferSlackNotificationDurableParams{
			Reason: "preference_digest", NotificationID: n, UserID: owner, Class: "automation",
			ItemKey: "notif:" + n.String(), Route: "digest", Kind: "schedule_error",
		}
	}
	deferred := func(t *testing.T, owner uuid.UUID, n uuid.UUID) int {
		t.Helper()
		return quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = $2`, owner, "notif:"+n.String())
	}

	// Session A locks the notifications row and deletes it inside a transaction; session B's
	// statement blocks on that lock after taking its snapshot (so its existence check sees the row),
	// and when A commits the settle finds the row gone. That holds: a lost line, never a duplicate.
	t.Run("a prune concurrent with the statement holds", func(t *testing.T) {
		u := fx.user(t)
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_error')`, n, u)

		// A deadline on every call, so a mis-ordered interleaving fails the test instead of hanging.
		ctx, cancel := context.WithTimeout(fx.ctx, 30*time.Second)
		defer cancel()
		a, err := fx.pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire session A: %v", err)
		}
		defer a.Release()
		tx, err := a.Begin(ctx)
		if err != nil {
			t.Fatalf("begin session A: %v", err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(ctx, `SELECT id FROM notifications WHERE id = $1 FOR UPDATE`, n); err != nil {
			t.Fatalf("session A lock: %v", err)
		}
		if tag, err := tx.Exec(ctx, `DELETE FROM notifications WHERE id = $1`, n); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("session A delete: %v (%d rows)", err, tag.RowsAffected())
		}

		type result struct {
			rows []store.DeferSlackNotificationDurableRow
			err  error
		}
		done := make(chan result, 1)
		go func() {
			rows, err := fx.q.DeferSlackNotificationDurable(ctx, params(u, n))
			done <- result{rows, err}
		}()

		// Commit only once B is waiting on A's row lock (its own statement text, not this poll's).
		blocked := false
		for !blocked && ctx.Err() == nil {
			select {
			case r := <-done:
				t.Fatalf("session B returned before session A committed: %+v (%v)", r.rows, r.err)
			default:
			}
			if err := fx.pool.QueryRow(ctx, `SELECT count(*) > 0 FROM pg_stat_activity
				WHERE pid <> pg_backend_pid() AND datname = current_database() AND wait_event_type = 'Lock'
				  AND query LIKE '%slack_suppressed_reason%'`).Scan(&blocked); err != nil {
				t.Fatalf("poll for the blocked statement: %v", err)
			}
			if !blocked {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if !blocked {
			t.Fatal("session B never blocked on session A's lock")
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("session A commit: %v", err)
		}

		select {
		case r := <-done:
			if r.err != nil || len(r.rows) != 0 {
				t.Fatalf("session B = %+v (%v), want zero rows (hold)", r.rows, r.err)
			}
		case <-ctx.Done():
			t.Fatal("session B did not return after session A committed")
		}
		if got := deferred(t, u, n); got != 0 {
			t.Fatalf("a concurrent prune left %d deferred rows, want none", got)
		}
		if got := quietScalar[int](t, fx, `SELECT count(*) FROM notifications WHERE id = $1`, n); got != 0 {
			t.Fatalf("the notification row is back (%d)", got)
		}
	})

	// With the row gone there is nothing to settle: the digest row is inserted, the digest claim owns
	// and renders it, and the renderer's title lookup finds no row (its fallback input).
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, owner, n uuid.UUID)
	}{
		{"never existed", func(*testing.T, uuid.UUID, uuid.UUID) {}},
		{"pruned", func(t *testing.T, owner, n uuid.UUID) {
			fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_error')`, n, owner)
			fx.exec(t, `DELETE FROM notifications WHERE id = $1`, n)
		}},
	} {
		t.Run("a missing notification row is deferred: "+c.name, func(t *testing.T) {
			u := fx.user(t)
			n := uuid.New()
			c.setup(t, u, n)
			rows, err := fx.q.DeferSlackNotificationDurable(fx.ctx, params(u, n))
			if err != nil || len(rows) != 1 || !rows[0].Inserted {
				t.Fatalf("a missing row: %+v (%v), want one inserted row", rows, err)
			}
			if got := quietScalar[int](t, fx, `SELECT count(*) FROM notifications WHERE id = $1`, n); got != 0 {
				t.Fatalf("the statement created %d notification rows", got)
			}
			if route := quietScalar[string](t, fx, `SELECT route FROM slack_deferred_items WHERE id = $1`, rows[0].ID); route != "digest" {
				t.Fatalf("deferred row route = %q, want digest", route)
			}
			claim := fx.claimDigest(t, u, "2026-12-01")
			if len(claim.OwnedIds) != 1 || claim.OwnedIds[0] != rows[0].ID {
				t.Fatalf("digest claim owns %v, want the deferred row %v", claim.OwnedIds, rows[0].ID)
			}
			listed := fx.renderedIDs(t, claim.ClaimID)
			if r, ok := listed[rows[0].ID]; !ok || r.Class != "automation" || r.Route != "digest" || r.Kind != "schedule_error" {
				t.Fatalf("ListSlackOwnedItems = %+v, want the deferred row", listed)
			}
			_, err = fx.q.GetSlackSummaryNotificationTitle(fx.ctx, store.GetSlackSummaryNotificationTitleParams{ID: n, UserID: u})
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("GetSlackSummaryNotificationTitle = %v, want pgx.ErrNoRows", err)
			}
		})
	}

	t.Run("an already settled notification holds", func(t *testing.T) {
		u := fx.user(t)
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind, slack_delivered_at, slack_suppressed_reason) VALUES ($1, $2, 'schedule_error', now(), 'preference')`, n, u)
		rows, err := fx.q.DeferSlackNotificationDurable(fx.ctx, params(u, n))
		if err != nil || len(rows) != 0 {
			t.Fatalf("a settled notification: %+v (%v), want zero rows", rows, err)
		}
		if got := deferred(t, u, n); got != 0 {
			t.Fatalf("an already-settled notification inserted %d rows", got)
		}
		if got := quietScalar[string](t, fx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1`, n); got != "preference" {
			t.Fatalf("the settled reason was rewritten to %q", got)
		}
		if claim := fx.claimDigest(t, u, "2026-12-01"); len(claim.OwnedIds) != 0 {
			t.Fatalf("digest claim owns %v, want nothing", claim.OwnedIds)
		}
	})
}

// Repeated folding across several 7-day periods: a digest counter that expires takes no further
// folds, is swept, and is replaced by a new counter, so a rendered counter never carries a
// contribution older than 7 days, however many periods pass.
func TestSlackDigestCounterRepeatedPeriodsLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u := fx.user(t)
	fx.seed(t, u, "digest", 200, "seed")
	send := fx.sendRow(t, u, "digest", "2026-12-01", "claimed", fx.boot, 0, nil)
	rendered := func() (store.ListSlackOwnedItemsRow, bool) {
		for _, r := range fx.renderedIDs(t, send) {
			if r.Class == "overflow" {
				return r, true
			}
		}
		return store.ListSlackOwnedItemsRow{}, false
	}

	seen := map[uuid.UUID]bool{}
	for period := 0; period < 3; period++ {
		// Two folds while the counter is young: it counts exactly these two.
		fx.deferRoute(t, u, "digest", fmt.Sprintf("p%d:a", period))
		c := fx.mustCounter(t, u, "digest")
		if seen[c.ID] || c.Folded != 1 {
			t.Fatalf("period %d: counter = %+v (ids seen %v), want a NEW counter folded 1", period, c, seen)
		}
		seen[c.ID] = true
		fx.deferRoute(t, u, "digest", fmt.Sprintf("p%d:b", period))
		r, ok := rendered()
		if !ok || r.ID != c.ID || r.Folded != 2 || time.Since(r.CreatedAt.Time) >= 7*24*time.Hour {
			t.Fatalf("period %d: rendered counter = %+v (found %v), want %v folded 2 and under 7 days old", period, r, ok, c.ID)
		}

		// Its oldest notice passes 7 days: it stops rendering and a further fold is dropped.
		fx.setCreatedAt(t, c.ID, "7 days 1 minute")
		if r, ok := rendered(); ok {
			t.Fatalf("period %d: an expired counter rendered: %+v", period, r)
		}
		fx.deferRoute(t, u, "digest", fmt.Sprintf("p%d:c", period))
		if got := fx.mustCounter(t, u, "digest"); got.ID != c.ID || got.Folded != 2 {
			t.Fatalf("period %d: expired counter after a fold = %+v, want unchanged (id %v, folded 2)", period, got, c.ID)
		}
		if r, ok := rendered(); ok {
			t.Fatalf("period %d: the expired counter rendered after a dropped fold: %+v", period, r)
		}

		// The gated sweep deletes it; the next period's first fold starts a new counter.
		if n := fx.sweep(t, true, 100); n != 1 || fx.exists(t, c.ID) {
			t.Fatalf("period %d: sweep deleted n=%d (exists=%v), want the expired counter only", period, n, fx.exists(t, c.ID))
		}
		if _, ok := fx.counter(t, u, "digest"); ok {
			t.Fatalf("period %d: a live counter remains after the sweep", period)
		}
	}
}

// Turning the digest off leaves a recent counter alone: the sweep removes only a counter whose
// oldest notice is 7 or more days old, whatever the owner's digest setting.
func TestSlackDigestOffKeepsRecentCounterLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u, other := fx.user(t), fx.user(t)
	if row, err := fx.q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{
		UserID: u, Automation: quietTxt("digest_only"), SetDigest: true, DigestAt: quietTime(8, 0),
	}); err != nil || !row.DigestAt.Valid {
		t.Fatalf("turn the digest on: %+v (%v)", row, err)
	}
	counter := fx.plantCounter(t, u, "digest", 3, 24*time.Hour)
	notices := fx.seed(t, u, "digest", 2, "n")

	row, err := fx.q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{
		UserID: u, Automation: quietTxt("ping"), SetDigest: true,
	})
	if err != nil || row.DigestAt.Valid || row.Automation != "ping" {
		t.Fatalf("turn the digest off: %+v (%v), want digest_at NULL and automation ping", row, err)
	}

	// Control: an expired counter of another owner is swept by the same pass.
	expired := fx.plantCounter(t, other, "digest", 1, 8*24*time.Hour)
	if n := fx.sweep(t, true, 100); n != 1 || fx.exists(t, expired) {
		t.Fatalf("sweep deleted n=%d (control exists=%v), want only the other owner's expired counter", n, fx.exists(t, expired))
	}
	if got := fx.mustCounter(t, u, "digest"); got.ID != counter || got.Folded != 3 {
		t.Fatalf("recent counter after the sweep = %+v, want id %v folded 3 untouched", got, counter)
	}
	for _, id := range notices {
		if !fx.exists(t, id) {
			t.Fatalf("recent digest notice %v was swept after the digest was turned off", id)
		}
	}
}

// The digest transitions are fenced on the owner's digest settings (CodeRabbit on PR #5011): the
// start and the skipped finishes apply only while digest_at, digest_set_at and the fenced zone still
// equal what the caller decided with; a save that is open when they run makes them wait and then
// refuse. A transition without the fence (the quiet summary) is unaffected.
func TestSlackDigestTransitionsAreFencedOnSettingsLiveDB(t *testing.T) {
	setAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	at := pgtype.Time{Microseconds: (8*60 + 30) * 60 * 1_000_000, Valid: true}
	seed := func(t *testing.T) (*quietFx, uuid.UUID, store.ClaimAndOwnSlackSendRow) {
		fx := newQuietFx(t)
		u := fx.user(t)
		fx.exec(t, `UPDATE users SET slack_tz = 'Europe/Bucharest', slack_tz_for_id = slack_resolved_id WHERE id = $1`, u)
		fx.exec(t, `INSERT INTO slack_notify_prefs (user_id, digest_at, digest_set_at) VALUES ($1, '08:30', $2)`, u, setAt)
		fx.seed(t, u, "digest", 2, "n")
		return fx, u, fx.claimDigest(t, u, "2026-12-01")
	}
	match := store.MarkSlackSendStartedParams{FenceDigest: true, FenceDigestAt: at, FenceDigestSetAt: quietTS(setAt), FenceTz: "Europe/Bucharest"}
	state := func(t *testing.T, fx *quietFx, id uuid.UUID) string {
		return quietScalar[string](t, fx, `SELECT state FROM slack_scheduled_sends WHERE id = $1`, id)
	}

	t.Run("unchanged settings start", func(t *testing.T) {
		fx, _, c := seed(t)
		p := match
		p.ID, p.Boot = c.ClaimID, fx.boot
		if n, err := fx.q.MarkSlackSendStarted(fx.ctx, p); err != nil || n != 1 {
			t.Fatalf("start under unchanged settings: n=%d err=%v", n, err)
		}
	})
	for _, c := range []struct {
		name, change string
	}{
		{"time changed", `UPDATE slack_notify_prefs SET digest_at = '09:00', digest_set_at = now() WHERE user_id = $1`},
		{"digest turned off", `UPDATE slack_notify_prefs SET digest_at = NULL, digest_set_at = NULL WHERE user_id = $1`},
		{"zone changed", `UPDATE users SET slack_tz = 'Asia/Kolkata' WHERE id = $1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx, u, cl := seed(t)
			fx.exec(t, c.change, u)
			p := match
			p.ID, p.Boot = cl.ClaimID, fx.boot
			if n, err := fx.q.MarkSlackSendStarted(fx.ctx, p); err != nil || n != 0 {
				t.Fatalf("start after %s: n=%d err=%v, want refused", c.name, n, err)
			}
			for _, st := range []string{"skipped_empty", "skipped_late"} {
				r, err := fx.q.FinishSlackSendSkipped(fx.ctx, store.FinishSlackSendSkippedParams{
					State: st, ID: cl.ClaimID, Boot: fx.boot, Release: st == "skipped_late",
					FenceDigest: true, FenceDigestAt: at, FenceDigestSetAt: quietTS(setAt), FenceTz: "Europe/Bucharest",
				})
				if err != nil || r.Fenced != 0 || r.Consumed != 0 || r.Released != 0 {
					t.Fatalf("%s after %s = %+v (%v), want refused with nothing consumed", st, c.name, r, err)
				}
			}
			if got := state(t, fx, cl.ClaimID); got != "claimed" {
				t.Fatalf("claim state = %s, want still claimed for the caller to release", got)
			}
			// The quiet summary path passes no fence and is unaffected.
			if n, err := fx.q.MarkSlackSendStarted(fx.ctx, store.MarkSlackSendStartedParams{ID: cl.ClaimID, Boot: fx.boot}); err != nil || n != 1 {
				t.Fatalf("unfenced start: n=%d err=%v", n, err)
			}
		})
	}
	t.Run("a save open during the start makes it wait, then refuse", func(t *testing.T) {
		fx, u, cl := seed(t)
		tx, err := fx.pool.Begin(fx.ctx)
		if err != nil {
			t.Fatalf("begin save: %v", err)
		}
		defer func() { _ = tx.Rollback(fx.ctx) }()
		if _, err := tx.Exec(fx.ctx, `UPDATE slack_notify_prefs SET digest_at = '09:00', digest_set_at = now() WHERE user_id = $1`, u); err != nil {
			t.Fatalf("open save: %v", err)
		}
		p := match
		p.ID, p.Boot = cl.ClaimID, fx.boot
		type res struct {
			n   int64
			err error
		}
		done := make(chan res, 1)
		go func() { n, err := fx.q.MarkSlackSendStarted(fx.ctx, p); done <- res{n, err} }()
		select {
		case r := <-done:
			t.Fatalf("start returned %+v while the save was open, want it to wait", r)
		case <-time.After(300 * time.Millisecond):
		}
		if err := tx.Commit(fx.ctx); err != nil {
			t.Fatalf("commit save: %v", err)
		}
		select {
		case r := <-done:
			if r.err != nil || r.n != 0 {
				t.Fatalf("start after the save committed: n=%d err=%v, want refused", r.n, r.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("start never returned after the save committed")
		}
	})
}
