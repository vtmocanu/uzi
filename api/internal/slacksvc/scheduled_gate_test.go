package slacksvc

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The recovery gate on the counter sweep and the zone refresh of a digest owner (PRD #4850 M2). A
// claim left by an earlier boot may still hold a counter report that only RecoverSlackSends
// subtracts, so no overflow counter is deleted until a recovery has succeeded in this process.

var errRecoverDown = errors.New("database unavailable")

// otherMaintenance are the hourly calls that never depend on recovery.
var otherMaintenance = []string{"MarkStaleSlackDecisions", "ListSlackUsersOverDeferredBound", "DeleteConsumedSlackDeferredItems", "RepairSlackDeferredBound"}

func TestSchedulerCounterSweepWaitsForARecoveryThenRunsOnce(t *testing.T) {
	e := newQuietSched(t, false)
	over := uuid.New()
	e.fs.overBound = []uuid.UUID{over}
	e.fs.errs["RecoverSlackSends"] = errRecoverDown

	e.tick() // the first hourly pass, recovery failing
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false}) {
		t.Fatalf("expired deletes with recovery failing = %v, want one that spares the counters", got)
	}
	for _, name := range otherMaintenance {
		if got := e.fs.callCount(name); got != 1 {
			t.Fatalf("%s called %d times, want 1: the rest of the hourly pass runs unchanged", name, got)
		}
	}

	e.clock.advance(time.Minute)
	e.tick() // recovery still failing: nothing new, and still no counter deletion
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false}) {
		t.Fatalf("expired deletes = %v after a second failing tick, want still the one", got)
	}

	delete(e.fs.errs, "RecoverSlackSends")
	e.clock.advance(time.Minute)
	e.tick() // the first recovery that succeeds makes up the sweep, once
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("expired deletes = %v, want the pending sweep with overflow after the recovery succeeded", got)
	}
	if e.fs.callCount("MarkStaleSlackDecisions") != 1 {
		t.Fatal("the pending sweep must not rerun the rest of the hourly pass")
	}

	e.clock.advance(time.Minute)
	e.tick() // recovered and nothing pending: no extra call
	if got := e.fs.expiredIncludeOverflow(); len(got) != 2 {
		t.Fatalf("expired deletes = %v, want no extra call once the sweep ran", got)
	}

	e.clock.advance(time.Hour)
	e.tick() // the next hourly pass includes the counters by itself
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false, true, true}) {
		t.Fatalf("expired deletes = %v, want the hourly pass to include overflow after recovery", got)
	}
}

func TestSchedulerHourlyIncludesCountersWhenRecoveryAlreadySucceeded(t *testing.T) {
	e := newQuietSched(t, false)
	e.s.recoverAtStart(context.Background())
	// The start recovery is the only one that succeeds: the tick's own recovery fails, so a pass that
	// counts only ticks' recoveries would spare the counters.
	e.fs.errs["RecoverSlackSends"] = errRecoverDown
	e.tick()
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{true}) {
		t.Fatalf("expired deletes = %v, want one that includes the counters (the start recovery counts) and no extra sweep", got)
	}
}

// The hourly pass that runs with recovery failing marks the counter sweep pending, and a recovery that
// first succeeds exactly on a later hourly tick (so the hourly pass itself includes the counters) clears
// it: one delete that tick, not the hourly pass followed by an extra sweep.
func TestSchedulerHourlyPassThatFollowsTheFirstRecoveryClearsThePendingSweep(t *testing.T) {
	e := newQuietSched(t, false)
	e.fs.errs["RecoverSlackSends"] = errRecoverDown
	e.tick() // hourly, recovery failing: the sweep is pending
	e.clock.advance(time.Minute)
	e.tick() // not hourly, still failing
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false}) {
		t.Fatalf("expired deletes = %v before any recovery succeeded, want the one that spared the counters", got)
	}

	delete(e.fs.errs, "RecoverSlackSends")
	e.clock.advance(time.Hour)
	e.tick() // hourly again, and the recovery succeeds on this very tick
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("expired deletes = %v, want the hourly pass with the counters and no extra call that tick", got)
	}
	e.clock.advance(time.Minute)
	e.tick()
	if got := e.fs.expiredIncludeOverflow(); len(got) != 2 {
		t.Fatalf("expired deletes = %v, want the pending sweep cleared by the hourly pass", got)
	}
}

func TestSchedulerStartRecoveryFailingKeepsTheCountersUntilATickRecovers(t *testing.T) {
	e := newQuietSched(t, false)
	e.fs.errs["RecoverSlackSends"] = errRecoverDown
	e.s.recoverAtStart(context.Background())
	if got := e.fs.callCount("RecoverSlackSends"); got != schedRecoverTries {
		t.Fatalf("start recovery tried %d times, want %d", got, schedRecoverTries)
	}
	e.tick()
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false}) {
		t.Fatalf("expired deletes = %v, want the counters spared while no recovery has succeeded", got)
	}
	delete(e.fs.errs, "RecoverSlackSends")
	e.clock.advance(time.Minute)
	e.tick()
	if got := e.fs.expiredIncludeOverflow(); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("expired deletes = %v, want the sweep after the tick's recovery succeeded", got)
	}
}

// The pending sweep is rounds like the hourly pass, and a failed delete keeps it pending for the
// next tick (bounded by the rounds cap and one store timeout per attempt).
func TestSchedulerPendingCounterSweepRoundsAndRetries(t *testing.T) {
	e := newQuietSched(t, false)
	e.fs.errs["RecoverSlackSends"] = errRecoverDown
	e.tick()
	delete(e.fs.errs, "RecoverSlackSends")

	e.fs.errs["DeleteExpiredSlackDeferredItems"] = errRecoverDown
	e.clock.advance(time.Minute)
	e.tick() // the pending sweep fails
	delete(e.fs.errs, "DeleteExpiredSlackDeferredItems")
	e.fs.expiredRows = func(call int) int64 {
		if call == 3 { // calls 1 (hourly) and 2 (the failed sweep) are done: the retry's first round is full
			return schedRetentionBatch
		}
		return 7
	}
	e.clock.advance(time.Minute)
	e.tick() // retried: full rounds until a short one
	got := e.fs.expiredIncludeOverflow()
	if !slices.Equal(got, []bool{false, true, true, true}) {
		t.Fatalf("expired deletes = %v, want the failed sweep, then its retry running one round to the short one", got)
	}
	e.clock.advance(time.Minute)
	e.tick()
	if got := e.fs.expiredIncludeOverflow(); len(got) != 4 {
		t.Fatalf("expired deletes = %v, want the sweep cleared once it succeeded", got)
	}
}

// --- the zone refresh of an owner whose only time is a digest

func TestLazyTZRefreshCoversADigestOnlyOwner(t *testing.T) {
	now := time.Now()
	stale := func(row *store.GetSlackNotifyContextRow) {
		row.SlackResolvedID = txt("U1")
		row.SlackLinkConfirmedAt = ts(now.Add(-72 * time.Hour))
		row.SlackTzFetchedAt = ts(now.Add(-25 * time.Hour))
		row.SlackTzForID = txt("U1")
	}
	noQuiet := func(r *store.GetSlackNotifyContextRow) { r.QuietStart, r.QuietEnd = pgtype.Time{}, pgtype.Time{} }
	withDigest := func(r *store.GetSlackNotifyContextRow) { r.DigestAt = clockTime(8, 30) }
	for _, tc := range []struct {
		name string
		edit func(*store.GetSlackNotifyContextRow)
		want int64
	}{
		{"a digest and both quiet fields unset", func(r *store.GetSlackNotifyContextRow) { stale(r); noQuiet(r); withDigest(r) }, 1},
		{"quiet hours only", func(r *store.GetSlackNotifyContextRow) { stale(r) }, 1},
		{"neither a digest nor quiet hours", func(r *store.GetSlackNotifyContextRow) { stale(r); noQuiet(r) }, 0},
		{"a digest and a fresh attempt", func(r *store.GetSlackNotifyContextRow) {
			stale(r)
			noQuiet(r)
			withDigest(r)
			r.SlackTzFetchedAt = ts(now.Add(-time.Hour))
		}, 0},
		{"a digest and an unlinked owner", func(r *store.GetSlackNotifyContextRow) {
			stale(r)
			noQuiet(r)
			withDigest(r)
			r.SlackResolvedID = pgtype.Text{}
		}, 0},
		{"a digest and an unconfirmed link", func(r *store.GetSlackNotifyContextRow) {
			stale(r)
			noQuiet(r)
			withDigest(r)
			r.SlackLinkConfirmedAt = pgtype.Timestamptz{}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := quietContext(false)
			tc.edit(&row)
			e := newSchedEnv(t, schedOpts{row: row, now: now})
			e.n.viewFor(context.Background(), parityUser)()
			waitLookups(e, tc.want)
			if got := e.sp.lookups.Load(); got != tc.want {
				t.Fatalf("zone fetches = %d, want %d", got, tc.want)
			}
		})
	}
}

// The digest scan hands lazyTZRefresh its own row type; the same eligibility applies to it.
func TestLazyTZRefreshFromADigestOwnerRow(t *testing.T) {
	now := time.Now()
	owner := func(edit func(*store.ListSlackDigestOwnersRow)) store.ListSlackDigestOwnersRow {
		r := store.ListSlackDigestOwnersRow{
			UserID: parityUser, DigestAt: clockTime(8, 30),
			SlackResolvedID: txt("U1"), SlackLinkConfirmedAt: ts(now.Add(-72 * time.Hour)),
			SlackTzFetchedAt: ts(now.Add(-25 * time.Hour)), SlackTzForID: txt("U1"),
		}
		if edit != nil {
			edit(&r)
		}
		return r
	}
	for _, tc := range []struct {
		name string
		row  store.ListSlackDigestOwnersRow
		want int64
	}{
		{"a stale owner", owner(nil), 1},
		{"a fresh attempt", owner(func(r *store.ListSlackDigestOwnersRow) { r.SlackTzFetchedAt = ts(now.Add(-time.Hour)) }), 0},
		{"an attempt for another id", owner(func(r *store.ListSlackDigestOwnersRow) {
			r.SlackTzFetchedAt, r.SlackTzForID = ts(now), txt("U0")
		}), 1},
		{"no link", owner(func(r *store.ListSlackDigestOwnersRow) { r.SlackLinkConfirmedAt = pgtype.Timestamptz{} }), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// RefreshUserTZ re-checks the cadence against the stored context, so the store holds the same
			// bookkeeping the scan row carries.
			ctxRow := store.GetSlackNotifyContextRow{
				DigestAt: tc.row.DigestAt, SlackResolvedID: tc.row.SlackResolvedID, SlackLinkConfirmedAt: tc.row.SlackLinkConfirmedAt,
				SlackTzFetchedAt: tc.row.SlackTzFetchedAt, SlackTzForID: tc.row.SlackTzForID,
			}
			e := newSchedEnv(t, schedOpts{row: ctxRow, now: now})
			e.n.lazyTZRefresh(parityUser, tzInputOfDigestOwner(tc.row))
			waitLookups(e, tc.want)
			if got := e.sp.lookups.Load(); got != tc.want {
				t.Fatalf("zone fetches = %d, want %d", got, tc.want)
			}
		})
	}
}

// waitLookups waits for want zone fetches (the refresh runs in the background), then a moment more so
// a spurious extra one would land.
func waitLookups(e *schedEnv, want int64) {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && e.sp.lookups.Load() < want {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
}
