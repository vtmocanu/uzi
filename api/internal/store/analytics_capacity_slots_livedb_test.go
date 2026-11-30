package store_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893: LiveDB tests of the sampled-slots statement pair (AnalyticsOwnerCapacitySlots and
// AnalyticsAllCapacitySlots) called directly with hand-built bucket arrays. A test that calls the
// all-scope statement runs in its own database (slotsDB), so that statement sees only the rows the
// test inserts; slotsDB clones the migrated head-query template, so a private database costs a
// file copy, not a migration. A test that calls only the owner statement uses the shared LiveDB
// database (slotsSharedOwner), where it seeds its own users and deletes them when it ends (the
// owner cascade removes their samples). The captured now is pinned to a historical instant as a
// belt and braces: a wall-clock sample another test writes can never fall below it.

// slotsDB returns a private database cloned from the migrated template, dropped when the test ends.
func slotsDB(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	ctx, dsn := standHeadQueryDB(t, "slots_")
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open private database: %v", err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

// slotsSharedOwner returns the shared LiveDB pool and one new owner (the email is unique per call),
// deleted with its samples when the test ends. Only owner-scoped statement calls may use it: the
// all-scope statement would read every other test's samples.
func slotsSharedOwner(t *testing.T, tag string) (context.Context, *pgxpool.Pool, uuid.UUID) {
	t.Helper()
	ctx, pool := openAnalyticsViewsDB(t)
	owner := seedCapUser(ctx, t, pool, "slots-"+tag+"-"+uuid.NewString()+"@e2e")
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, owner); err != nil {
			t.Errorf("delete owner %s: %v", owner, err)
		}
	})
	return ctx, pool, owner
}

// slotsGrid is the five-minute grid origin of these tests.
var slotsGrid = time.Date(2001, time.January, 1, 0, 0, 0, 0, time.UTC)

// slotsAt is grid point k (k counts five-minute buckets from slotsGrid).
func slotsAt(k int) time.Time { return slotsGrid.Add(time.Duration(k) * 5 * time.Minute) }

// slotsDay is the start of the day d (d = 0 is slotsGrid's day, negative before it).
func slotsDay(d int) time.Time { return slotsGrid.AddDate(0, 0, d) }

// slotSample is one worker_capacity_samples row. Zero Fresh is online, zero Attribution is owner.
type slotSample struct {
	Worker      uuid.UUID
	User        uuid.UUID
	At          time.Time
	Fresh       string
	Cap         *int32 // nil = unknown
	Unavailable bool   // attribution unavailable: the three counts are NULL
	Ordinary    int32
	CrossCheck  int32
	Chat        int32
	Ephemeral   bool
	Isolated    bool
}

func insertSlotSample(ctx context.Context, t *testing.T, pool *pgxpool.Pool, s slotSample) {
	t.Helper()
	if s.Fresh == "" {
		s.Fresh = "online"
	}
	attribution := "owner"
	var ord, cc, chat any = s.Ordinary, s.CrossCheck, s.Chat
	if s.Unavailable {
		attribution, ord, cc, chat = "unavailable", nil, nil, nil
	}
	mustExec(ctx, t, pool, `INSERT INTO worker_capacity_samples (
	        worker_id, bucket_start, user_id, observed_at, freshness, worker_kind, ephemeral, isolated_lane,
	        max_concurrent_runs, attribution, ordinary_active, cross_check_lane_active, chat_active)
	    VALUES ($1, $2, $3, $2, $4, 'external', $5, $6, $7, $8, $9, $10, $11)`,
		s.Worker, s.At, s.User, s.Fresh, s.Ephemeral, s.Isolated, s.Cap, attribution, ord, cc, chat)
}

func slotsCap(v int32) *int32 { return &v }

// slotsCall is one invocation of either statement; Owner zero = the all-scope statement.
type slotsCall struct {
	Owner         uuid.UUID
	Now           time.Time
	From          time.Time
	Starts, Ends  []time.Time
	OutsideBefore pgtype.Timestamptz // zero value = From
}

// slotsNegInf is the '-infinity' outside_before a window other than all passes.
var slotsNegInf = pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}

// slotsRows runs the statement and returns its rows in the owner statement's row type (the two
// generated row types have identical fields).
func slotsRows(ctx context.Context, t *testing.T, q *store.Queries, c slotsCall) []store.AnalyticsOwnerCapacitySlotsRow {
	t.Helper()
	before := c.OutsideBefore
	if !before.Valid {
		before = spendTS(c.From)
	}
	if c.Owner != uuid.Nil {
		rows, err := q.AnalyticsOwnerCapacitySlots(ctx, store.AnalyticsOwnerCapacitySlotsParams{
			Now: spendTS(c.Now), From: spendTS(c.From), UserID: c.Owner,
			BucketStarts: spendTSs(c.Starts), BucketEnds: spendTSs(c.Ends), OutsideBefore: before,
		})
		if err != nil {
			t.Fatalf("AnalyticsOwnerCapacitySlots: %v", err)
		}
		return rows
	}
	rows, err := q.AnalyticsAllCapacitySlots(ctx, store.AnalyticsAllCapacitySlotsParams{
		Now: spendTS(c.Now), From: spendTS(c.From),
		BucketStarts: spendTSs(c.Starts), BucketEnds: spendTSs(c.Ends), OutsideBefore: before,
	})
	if err != nil {
		t.Fatalf("AnalyticsAllCapacitySlots: %v", err)
	}
	out := make([]store.AnalyticsOwnerCapacitySlotsRow, len(rows))
	for i, r := range rows {
		out[i] = store.AnalyticsOwnerCapacitySlotsRow(r)
	}
	return out
}

// slotsWant is every counter of a row except the scope columns.
type slotsWant struct {
	Sampled, Capacity, CapacityCap, Use, UseCap, UseOrd, UseCross, UseChat int64
	Samples, Stale, UnknownCap, Unattributed, Ephemeral, Isolated          int64
}

func slotsGot(r store.AnalyticsOwnerCapacitySlotsRow) slotsWant {
	return slotsWant{
		Sampled: r.SampledSlots, Capacity: r.CapacitySlots, CapacityCap: r.CapacityCapSum, Use: r.UseSlots,
		UseCap: r.UseCapSum, UseOrd: r.UseOrdinarySum, UseCross: r.UseCrossCheckSum, UseChat: r.UseChatSum,
		Samples: r.Samples, Stale: r.StaleOrOffline, UnknownCap: r.UnknownCap, Unattributed: r.Unattributed,
		Ephemeral: r.EphemeralSamples, Isolated: r.IsolatedLaneSamples,
	}
}

func wantSlots(t *testing.T, what string, r store.AnalyticsOwnerCapacitySlotsRow, idx int32, want slotsWant) {
	t.Helper()
	if r.Idx != idx {
		t.Errorf("%s: idx = %d, want %d", what, r.Idx, idx)
	}
	if got := slotsGot(r); got != want {
		t.Errorf("%s: counters\n got  %+v\n want %+v", what, got, want)
	}
}

func wantScope(t *testing.T, what string, r store.AnalyticsOwnerCapacitySlotsRow, history *time.Time, outside int64) {
	t.Helper()
	switch {
	case history == nil && r.HistoryStart.Valid:
		t.Errorf("%s: history_start = %v, want NULL", what, r.HistoryStart.Time)
	case history != nil && (!r.HistoryStart.Valid || !r.HistoryStart.Time.Equal(*history)):
		t.Errorf("%s: history_start = %v (valid %v), want %v", what, r.HistoryStart.Time, r.HistoryStart.Valid, *history)
	}
	if r.OutsideCalendarSamples != outside {
		t.Errorf("%s: outside_calendar_samples = %d, want %d", what, r.OutsideCalendarSamples, outside)
	}
}

func tp(t time.Time) *time.Time { return &t }

// TestAnalyticsCapacitySlotsMixedBucketsLiveDB seeds one owner with mixed sample classes in the
// first of three day buckets, an empty bucket between sampled buckets, and a second owner whose
// samples the owner statement must never see (and the all-scope statement must).
func TestAnalyticsCapacitySlotsMixedBucketsLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "slots-mixed-u@e2e")
	v := seedCapUser(ctx, t, pool, "slots-mixed-v@e2e")
	wa, wb, wv := uuid.New(), uuid.New(), uuid.New()
	add := func(s slotSample) { insertSlotSample(ctx, t, pool, s) }

	// Day 0 (2001-01-01), five grid points:
	//  p0 A online cap 4 owner ord 2 cc 1 (isolated lane); B online cap 8 owner ord 3 chat 1 (ephemeral)
	//  p1 A online cap 4 unavailable                          -> capacity point, not a use point
	//  p2 A online, unknown cap                               -> out of capacity and use
	//  p3 A stale cap 4; B offline unknown cap (unavailable)  -> capacity point with cap 0, use point with 0
	//  p4 A online cap 4 owner ord 1; B stale cap 8 (ephemeral)
	add(slotSample{Worker: wa, User: u, At: slotsAt(0), Cap: slotsCap(4), Ordinary: 2, CrossCheck: 1, Isolated: true})
	add(slotSample{Worker: wb, User: u, At: slotsAt(0), Cap: slotsCap(8), Ordinary: 3, Chat: 1, Ephemeral: true})
	add(slotSample{Worker: wa, User: u, At: slotsAt(1), Cap: slotsCap(4), Unavailable: true})
	add(slotSample{Worker: wa, User: u, At: slotsAt(2), Cap: nil, Ordinary: 7})
	add(slotSample{Worker: wa, User: u, At: slotsAt(3), Fresh: "stale", Cap: slotsCap(4)})
	add(slotSample{Worker: wb, User: u, At: slotsAt(3), Fresh: "offline", Cap: nil, Unavailable: true, Ephemeral: true})
	add(slotSample{Worker: wa, User: u, At: slotsAt(4), Cap: slotsCap(4), Ordinary: 1})
	add(slotSample{Worker: wb, User: u, At: slotsAt(4), Fresh: "stale", Cap: slotsCap(8), Ephemeral: true})
	// Day 1 has no sample of the owner. Day 2 has one use point.
	add(slotSample{Worker: wa, User: u, At: slotsDay(2), Cap: slotsCap(4), Ordinary: 2})
	// One owner sample before the calendar, on day -1.
	before := slotsDay(0).Add(-5 * time.Minute)
	add(slotSample{Worker: wa, User: u, At: before, Cap: slotsCap(4), Ordinary: 1})
	// The other user: a sample in day 1 and one before the calendar, further back.
	vBefore := slotsDay(-2)
	add(slotSample{Worker: wv, User: v, At: slotsDay(1), Cap: slotsCap(6), Ordinary: 3})
	add(slotSample{Worker: wv, User: v, At: vBefore, Cap: slotsCap(6), Ordinary: 3})

	now := slotsDay(3)
	starts := []time.Time{slotsDay(0), slotsDay(1), slotsDay(2)}
	ends := []time.Time{slotsDay(1), slotsDay(2), slotsDay(3)}
	call := slotsCall{Now: now, From: slotsDay(0), Starts: starts, Ends: ends}

	t.Run("owner", func(t *testing.T) {
		c := call
		c.Owner = u
		rows := slotsRows(ctx, t, q, c)
		if len(rows) != 3 {
			t.Fatalf("%d rows, want one per bucket (3)", len(rows))
		}
		// Day 0: 5 sampled points; the unknown-cap point is out of capacity and use.
		wantSlots(t, "day 0", rows[0], 1, slotsWant{
			Sampled: 5, Capacity: 4, CapacityCap: 12 + 4 + 0 + 4, Use: 3, UseCap: 12 + 0 + 4, UseOrd: 5 + 0 + 1, UseCross: 1, UseChat: 1,
			Samples: 8, Stale: 3, UnknownCap: 1, Unattributed: 1, Ephemeral: 3, Isolated: 1,
		})
		// The disjoint classes tile the samples: use samples (3) + unattributed + unknown cap + stale or offline.
		g := slotsGot(rows[0])
		if useSamples := g.Samples - g.Unattributed - g.UnknownCap - g.Stale; useSamples != 3 {
			t.Errorf("day 0: use samples by identity = %d, want 3", useSamples)
		}
		// Day 1: a bucket with no sample of this owner is all zeros (the other user's sample is not read).
		wantSlots(t, "empty day 1", rows[1], 2, slotsWant{})
		wantSlots(t, "day 2", rows[2], 3, slotsWant{
			Sampled: 1, Capacity: 1, CapacityCap: 4, Use: 1, UseCap: 4, UseOrd: 2, Samples: 1,
		})
		// Scope: the earliest owner sample is the one before the calendar; one sample is outside it.
		for i, r := range rows {
			wantScope(t, "owner row "+strconv.Itoa(i), r, tp(before), 1)
		}
		// With outside_before = -infinity (a window other than all) nothing is outside the calendar.
		c.OutsideBefore = slotsNegInf
		for i, r := range slotsRows(ctx, t, q, c) {
			wantScope(t, "owner -infinity row "+strconv.Itoa(i), r, tp(before), 0)
		}
	})

	t.Run("all users", func(t *testing.T) {
		rows := slotsRows(ctx, t, q, call)
		if len(rows) != 3 {
			t.Fatalf("%d rows, want 3", len(rows))
		}
		wantSlots(t, "all day 0", rows[0], 1, slotsWant{
			Sampled: 5, Capacity: 4, CapacityCap: 20, Use: 3, UseCap: 16, UseOrd: 6, UseCross: 1, UseChat: 1,
			Samples: 8, Stale: 3, UnknownCap: 1, Unattributed: 1, Ephemeral: 3, Isolated: 1,
		})
		wantSlots(t, "all day 1", rows[1], 2, slotsWant{
			Sampled: 1, Capacity: 1, CapacityCap: 6, Use: 1, UseCap: 6, UseOrd: 3, Samples: 1,
		})
		wantSlots(t, "all day 2", rows[2], 3, slotsWant{
			Sampled: 1, Capacity: 1, CapacityCap: 4, Use: 1, UseCap: 4, UseOrd: 2, Samples: 1,
		})
		// Both users' pre-calendar samples are outside the calendar; the earliest is the other user's.
		wantScope(t, "all", rows[0], tp(vBefore), 2)
	})
}

// TestAnalyticsCapacitySlotsMatchingSamplesLiveDB: one bucket, two grid points. Point A has one
// attributed sample; point B has the same attributed sample (another worker) plus an online
// unattributed sample. The percentage's numerator and denominator come only from point A, while
// capacity (and so online slots) counts both points.
func TestAnalyticsCapacitySlotsMatchingSamplesLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "slots-ab-u@e2e")
	w1, w2, w3 := uuid.New(), uuid.New(), uuid.New()
	insertSlotSample(ctx, t, pool, slotSample{Worker: w1, User: u, At: slotsAt(0), Cap: slotsCap(4), Ordinary: 2})
	insertSlotSample(ctx, t, pool, slotSample{Worker: w2, User: u, At: slotsAt(1), Cap: slotsCap(4), Ordinary: 2})
	insertSlotSample(ctx, t, pool, slotSample{Worker: w3, User: u, At: slotsAt(1), Cap: slotsCap(4), Unavailable: true})

	call := slotsCall{Now: slotsDay(1), From: slotsDay(0), Starts: []time.Time{slotsDay(0)}, Ends: []time.Time{slotsDay(1)}}
	want := slotsWant{
		Sampled: 2, Capacity: 2, CapacityCap: 4 + 8, Use: 1, UseCap: 4, UseOrd: 2,
		Samples: 3, Unattributed: 1,
	}
	call.Owner = u
	rows := slotsRows(ctx, t, q, call)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	wantSlots(t, "owner", rows[0], 1, want)
	call.Owner = uuid.Nil
	rows = slotsRows(ctx, t, q, call)
	if len(rows) != 1 {
		t.Fatalf("all: %d rows, want 1", len(rows))
	}
	wantSlots(t, "all", rows[0], 1, want)
}

// TestAnalyticsCapacitySlotsHalfOpenGridLiveDB: a grid point belongs to the bucket with
// start <= g < end. A short (23 hour) day and the partial final bucket (end clipped to now) put
// the boundary samples on the right side.
func TestAnalyticsCapacitySlotsHalfOpenGridLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "slots-edge-u@e2e")
	w := uuid.New()
	day1 := slotsDay(0).Add(23 * time.Hour) // a 23-hour first bucket, as on a spring-forward day
	now := day1.Add(24*time.Hour + 10*time.Minute)
	for _, at := range []time.Time{
		day1.Add(-5 * time.Minute), // last point of bucket 0
		day1,                       // first point of bucket 1: the bucket_end of bucket 0 is exclusive
		day1.Add(24 * time.Hour),   // first point of the partial bucket 2
		now.Add(-5 * time.Minute),  // last point before now: counted
		now,                        // at now: never read
		now.Add(5 * time.Minute),   // after now: never read
	} {
		insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: u, At: at, Cap: slotsCap(4), Ordinary: 1})
	}
	// The calendar's last bucket nominally runs a day, clipped by now to ten minutes.
	starts := []time.Time{slotsDay(0), day1, day1.Add(24 * time.Hour)}
	ends := []time.Time{day1, day1.Add(24 * time.Hour), day1.Add(48 * time.Hour)}
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		rows := slotsRows(ctx, t, q, slotsCall{Owner: owner, Now: now, From: slotsDay(0), Starts: starts, Ends: ends})
		if len(rows) != 3 {
			t.Fatalf("owner=%v: %d rows, want 3", owner != uuid.Nil, len(rows))
		}
		one := slotsWant{Sampled: 1, Capacity: 1, CapacityCap: 4, Use: 1, UseCap: 4, UseOrd: 1, Samples: 1}
		two := slotsWant{Sampled: 2, Capacity: 2, CapacityCap: 8, Use: 2, UseCap: 8, UseOrd: 2, Samples: 2}
		wantSlots(t, "bucket 0", rows[0], 1, one)
		wantSlots(t, "bucket 1", rows[1], 2, one)
		wantSlots(t, "partial bucket 2", rows[2], 3, two)
		// A sample at now is excluded from history_start's range too: the earliest sample is bucket 0's.
		wantScope(t, "scope", rows[0], tp(day1.Add(-5*time.Minute)), 0)
	}
}

// TestAnalyticsCapacitySlotsCalendarEndIsExclusiveLiveDB: a calendar that ends before now (the
// last bucket's end is not clipped by now) does not absorb the samples at and after its end into
// its last bucket, although those samples are before now.
func TestAnalyticsCapacitySlotsCalendarEndIsExclusiveLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "slots-end-u@e2e")
	w := uuid.New()
	for _, at := range []time.Time{slotsDay(0), slotsDay(1).Add(-5 * time.Minute), slotsDay(1), slotsDay(1).Add(5 * time.Minute)} {
		insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: u, At: at, Cap: slotsCap(4), Ordinary: 1})
	}
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		rows := slotsRows(ctx, t, q, slotsCall{Owner: owner, Now: slotsDay(2), From: slotsDay(0),
			Starts: []time.Time{slotsDay(0)}, Ends: []time.Time{slotsDay(1)}})
		if len(rows) != 1 {
			t.Fatalf("%d rows, want 1", len(rows))
		}
		wantSlots(t, "bucket", rows[0], 1, slotsWant{Sampled: 2, Capacity: 2, CapacityCap: 8, Use: 2, UseCap: 8, UseOrd: 2, Samples: 2})
	}
}

// TestAnalyticsCapacitySlotsNowIsExclusiveInScopeLiveDB: samples at now and after now are absent
// from the outside count and history_start as well as from the buckets.
func TestAnalyticsCapacitySlotsNowIsExclusiveInScopeLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "slots-now-u@e2e")
	w := uuid.New()
	now := slotsAt(10)
	for _, at := range []time.Time{slotsAt(8), slotsAt(9), now, slotsAt(11)} {
		insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: u, At: at, Cap: slotsCap(4), Ordinary: 1})
	}
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		// A calendar that starts at the first sample and covers the day; from = bucket start.
		rows := slotsRows(ctx, t, q, slotsCall{Owner: owner, Now: now, From: slotsAt(8),
			Starts: []time.Time{slotsAt(8)}, Ends: []time.Time{slotsAt(8).Add(24 * time.Hour)},
			OutsideBefore: spendTS(now)})
		if len(rows) != 1 {
			t.Fatalf("%d rows, want 1", len(rows))
		}
		wantSlots(t, "bucket", rows[0], 1, slotsWant{Sampled: 2, Capacity: 2, CapacityCap: 8, Use: 2, UseCap: 8, UseOrd: 2, Samples: 2})
		// outside_before = now counts every read sample below now: the two in the bucket. The
		// samples at now and after are excluded.
		wantScope(t, "scope", rows[0], tp(slotsAt(8)), 2)
		// From = the bucket start: nothing is before it.
		rows = slotsRows(ctx, t, q, slotsCall{Owner: owner, Now: now, From: slotsAt(8),
			Starts: []time.Time{slotsAt(8)}, Ends: []time.Time{slotsAt(8).Add(24 * time.Hour)}})
		wantScope(t, "scope from=start", rows[0], tp(slotsAt(8)), 0)
	}
}

// TestAnalyticsCapacitySlotsZeroBucketCalendarLiveDB: an empty calendar still returns exactly one
// row (idx 0) so the scope columns travel, with every counter zero.
func TestAnalyticsCapacitySlotsZeroBucketCalendarLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u, other := seedCapUser(ctx, t, pool, "slots-zero-u@e2e"), seedCapUser(ctx, t, pool, "slots-zero-v@e2e")
	w, wo := uuid.New(), uuid.New()
	now := slotsDay(1)
	insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: u, At: slotsAt(3), Cap: slotsCap(4), Ordinary: 1})
	insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: u, At: slotsAt(7), Cap: slotsCap(4), Ordinary: 1})
	insertSlotSample(ctx, t, pool, slotSample{Worker: wo, User: other, At: slotsAt(1), Cap: slotsCap(4), Ordinary: 1})

	// window=all inputs for an owner with samples and no runs: from = now, no buckets, outside_before = from.
	owner := slotsRows(ctx, t, q, slotsCall{Owner: u, Now: now, From: now, Starts: []time.Time{}, Ends: []time.Time{}})
	if len(owner) != 1 {
		t.Fatalf("owner: %d rows, want exactly 1", len(owner))
	}
	wantSlots(t, "owner", owner[0], 0, slotsWant{})
	wantScope(t, "owner", owner[0], tp(slotsAt(3)), 2)

	all := slotsRows(ctx, t, q, slotsCall{Now: now, From: now, Starts: []time.Time{}, Ends: []time.Time{}})
	if len(all) != 1 {
		t.Fatalf("all: %d rows, want exactly 1", len(all))
	}
	wantSlots(t, "all", all[0], 0, slotsWant{})
	wantScope(t, "all", all[0], tp(slotsAt(1)), 3)
}

// TestAnalyticsCapacitySlotsFutureOnlySamplesLiveDB: the only in-scope samples sit at now and
// after it, so nothing is visible: the window=all inputs (no runs) give one idx-0 row with a NULL
// history_start and no outside samples, and a fixed window gives all-zero buckets. The owner
// statement runs with another user's visible sample in the same database; the all-scope statement
// runs in a database holding the future samples alone.
func TestAnalyticsCapacitySlotsFutureOnlySamplesLiveDB(t *testing.T) {
	now := slotsDay(3)
	futureOnly := func(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user uuid.UUID) {
		w := uuid.New()
		insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: user, At: now, Cap: slotsCap(4), Ordinary: 1})
		insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: user, At: now.Add(5 * time.Minute), Cap: slotsCap(4), Ordinary: 1})
	}
	// Three day buckets ending at now.
	starts := []time.Time{slotsDay(0), slotsDay(1), slotsDay(2)}
	ends := []time.Time{slotsDay(1), slotsDay(2), slotsDay(3)}
	check := func(t *testing.T, ctx context.Context, q *store.Queries, owner uuid.UUID) {
		t.Helper()
		// (a) window=all inputs and no runs: from = now, no buckets, outside_before = now.
		rows := slotsRows(ctx, t, q, slotsCall{Owner: owner, Now: now, From: now, Starts: []time.Time{}, Ends: []time.Time{}, OutsideBefore: spendTS(now)})
		if len(rows) != 1 {
			t.Fatalf("window=all: %d rows, want exactly 1", len(rows))
		}
		wantSlots(t, "window=all", rows[0], 0, slotsWant{})
		wantScope(t, "window=all", rows[0], nil, 0)
		// (b) a fixed window: every bucket all-zero, history_start NULL.
		rows = slotsRows(ctx, t, q, slotsCall{Owner: owner, Now: now, From: slotsDay(0), Starts: starts, Ends: ends, OutsideBefore: slotsNegInf})
		if len(rows) != 3 {
			t.Fatalf("fixed window: %d rows, want 3", len(rows))
		}
		for i, r := range rows {
			wantSlots(t, "fixed bucket "+strconv.Itoa(i), r, int32(i+1), slotsWant{})
			wantScope(t, "fixed bucket "+strconv.Itoa(i), r, nil, 0)
		}
	}
	t.Run("owner", func(t *testing.T) {
		ctx, pool, u := slotsSharedOwner(t, "future-u")
		other := seedCapUser(ctx, t, pool, "slots-future-v-"+uuid.NewString()+"@e2e")
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, other); err != nil {
				t.Errorf("delete user %s: %v", other, err)
			}
		})
		futureOnly(ctx, t, pool, u)
		// Another user's visible sample: it must not leak into the owner's history_start or outside count.
		insertSlotSample(ctx, t, pool, slotSample{Worker: uuid.New(), User: other, At: slotsDay(1), Cap: slotsCap(4), Ordinary: 1})
		check(t, ctx, store.New(pool), u)
	})
	t.Run("all users", func(t *testing.T) {
		ctx, pool := slotsDB(t)
		u := seedCapUser(ctx, t, pool, "slots-future-all@e2e")
		futureOnly(ctx, t, pool, u)
		check(t, ctx, store.New(pool), uuid.Nil)
	})
}

// slotsPCMBeginner begins every transaction with a SET LOCAL plan_cache_mode, standing in for a
// pool whose connections carry a non-default mode.
type slotsPCMBeginner struct {
	beginner store.AnalyticsBeginner
	mode     string
}

func (b slotsPCMBeginner) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	tx, err := b.beginner.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	if b.mode != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = "+b.mode); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
	}
	return tx, nil
}

// slotsPlanCacheMode reads plan_cache_mode through a savepoint of the snapshot (a read, so the
// savepoint's release changes no setting).
func slotsPlanCacheMode(ctx context.Context, t *testing.T, s *store.AnalyticsSnapshot) string {
	t.Helper()
	var mode string
	gaugeErr, err := s.Savepoint(ctx, func(ctx context.Context, _ *store.Queries, db store.DBTX) error {
		return db.QueryRow(ctx, `SELECT current_setting('plan_cache_mode')`).Scan(&mode)
	})
	if err != nil || gaugeErr != nil {
		t.Fatalf("read plan_cache_mode: %v / %v", err, gaugeErr)
	}
	return mode
}

// TestAnalyticsCapacitySlotsForceCustomPlansRestoresLiveDB: ForceCustomPlans sets
// force_custom_plan for the rest of the snapshot transaction and its restore puts back whatever
// the transaction had before, whether the default or another mode.
func TestAnalyticsCapacitySlotsForceCustomPlansRestoresLiveDB(t *testing.T) {
	ctx, pool := openAnalyticsViewsDB(t)
	for _, c := range []struct{ name, start, want string }{
		{"default mode", "", "auto"},
		{"another mode", "force_generic_plan", "force_generic_plan"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := store.RunAnalyticsSnapshot(ctx, slotsPCMBeginner{beginner: pool, mode: c.start}, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
				if got := slotsPlanCacheMode(ctx, t, s); got != c.want {
					t.Errorf("before: plan_cache_mode = %q, want %q", got, c.want)
				}
				restore, err := s.ForceCustomPlans(ctx)
				if err != nil {
					t.Fatalf("ForceCustomPlans: %v", err)
				}
				if got := slotsPlanCacheMode(ctx, t, s); got != "force_custom_plan" {
					t.Errorf("forced: plan_cache_mode = %q, want force_custom_plan", got)
				}
				if err := restore(ctx); err != nil {
					t.Fatalf("restore: %v", err)
				}
				if got := slotsPlanCacheMode(ctx, t, s); got != c.want {
					t.Errorf("restored: plan_cache_mode = %q, want %q", got, c.want)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// slotsGenericPlans runs the owner slots statement n times in one snapshot on beginner's single
// connection (optionally under ForceCustomPlans) and returns the generic and custom plan counts
// pg_prepared_statements records for that statement on that connection's session.
func slotsGenericPlans(ctx context.Context, t *testing.T, beginner store.AnalyticsBeginner, call slotsCall, n int, force bool) (generic, custom int64) {
	t.Helper()
	err := store.RunAnalyticsSnapshot(ctx, beginner, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		if force {
			if _, err := s.ForceCustomPlans(ctx); err != nil {
				return err
			}
		}
		for i := 0; i < n; i++ {
			rows, err := s.Q.AnalyticsOwnerCapacitySlots(ctx, store.AnalyticsOwnerCapacitySlotsParams{
				Now: spendTS(call.Now), From: spendTS(call.From), UserID: call.Owner,
				BucketStarts: spendTSs(call.Starts), BucketEnds: spendTSs(call.Ends), OutsideBefore: spendTS(call.From),
			})
			if err != nil {
				return err
			}
			if len(rows) != len(call.Starts) {
				t.Errorf("execution %d: %d rows, want %d", i, len(rows), len(call.Starts))
			}
		}
		// The statement text begins with its sqlc name line; the LIKE pattern is a parameter so
		// this query's own text never matches itself.
		gaugeErr, err := s.Savepoint(ctx, func(ctx context.Context, _ *store.Queries, db store.DBTX) error {
			return db.QueryRow(ctx,
				`SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE statement LIKE $1`,
				"%name: AnalyticsOwnerCapacitySlots :many%").Scan(&generic, &custom)
		})
		if err != nil {
			return err
		}
		return gaugeErr
	})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return generic, custom
}

// TestAnalyticsCapacitySlotsCustomPlanControlLiveDB: under ForceCustomPlans eight executions of
// the owner statement on one connection record no generic plan; the same run without it, on its
// own fresh connection, is logged only (the default mode may or may not have switched to a generic
// plan by then).
func TestAnalyticsCapacitySlotsCustomPlanControlLiveDB(t *testing.T) {
	ctx, pool, u := slotsSharedOwner(t, "plans-u")
	w := uuid.New()
	for k := 0; k < 40; k++ {
		insertSlotSample(ctx, t, pool, slotSample{Worker: w, User: u, At: slotsAt(k), Cap: slotsCap(4), Ordinary: int32(k % 3)})
	}
	call := slotsCall{Owner: u, Now: slotsDay(1), From: slotsDay(0), Starts: []time.Time{slotsDay(0)}, Ends: []time.Time{slotsDay(1)}}

	forced, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = forced.Close(context.Background()) }()
	generic, custom := slotsGenericPlans(ctx, t, forced, call, 8, true)
	t.Logf("ForceCustomPlans: generic_plans=%d custom_plans=%d after 8 executions", generic, custom)
	if generic != 0 {
		t.Errorf("generic_plans = %d under ForceCustomPlans, want 0", generic)
	}
	if custom == 0 {
		t.Errorf("custom_plans = 0: the statement was not found as a prepared statement, so the control proved nothing")
	}

	plain, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = plain.Close(context.Background()) }()
	generic, custom = slotsGenericPlans(ctx, t, plain, call, 8, false)
	t.Logf("default plan_cache_mode (not asserted): generic_plans=%d custom_plans=%d after 8 executions", generic, custom)
}
