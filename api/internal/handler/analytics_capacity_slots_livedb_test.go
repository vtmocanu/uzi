package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893: the Capacity slots series through the real router and a real database. Samples are
// inserted straight into worker_capacity_samples, one series per worker. The fixture clock is
// June 15, 12:00 UTC of the test's own calendar year, which is on the five-minute grid. A test that
// reads the all-users statement (or asserts an all-users figure) runs in a database of its own
// (newCapFixture private); an owner-scoped test uses its own users in the shared database.

// slotsSeed describes the samples of one series. A zero Fresh is online, and a zero Cap with Unknown
// unset is cap 0, so use slotsCapOf for a cap and Unknown for a NULL cap.
type slotsSeed struct {
	Fresh                      string
	Cap                        *int32
	Unavailable                bool
	Ordinary, CrossCheck, Chat int32
	Ephemeral, Isolated        bool
}

func slotsCapOf(v int32) *int32 { return &v }

// slotsSeries inserts one worker's samples at every grid point in [from, to).
func (f *anFixture) slotsSeries(worker, user uuid.UUID, from, to time.Time, s slotsSeed) {
	f.t.Helper()
	if s.Fresh == "" {
		s.Fresh = "online"
	}
	attribution := "owner"
	var ord, cc, chat any = s.Ordinary, s.CrossCheck, s.Chat
	if s.Unavailable {
		attribution, ord, cc, chat = "unavailable", nil, nil, nil
	}
	cliMustExec(f.t, f.pool, `INSERT INTO worker_capacity_samples (
	        worker_id, bucket_start, user_id, observed_at, freshness, worker_kind, ephemeral, isolated_lane,
	        max_concurrent_runs, attribution, ordinary_active, cross_check_lane_active, chat_active)
	    SELECT $1, g, $2, g, $4, 'external', $5, $6, $7, $8, $9, $10, $11
	    FROM generate_series($3::timestamptz, $12::timestamptz - interval '5 minutes', interval '5 minutes') AS g`,
		worker, user, from, s.Fresh, s.Ephemeral, s.Isolated, s.Cap, attribution, ord, cc, chat, to)
}

func slotsDayAt(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// slotsBucketAt returns the slots bucket whose envelope bucket starts at start.
func slotsBucketAt(t *testing.T, dto apitypes.AnalyticsCapacityDTO, start time.Time) apitypes.AnalyticsCapacitySlotsBucketDTO {
	t.Helper()
	if dto.Slots == nil {
		t.Fatal("the response has no slots member")
	}
	if len(dto.Slots.Buckets) != len(dto.Buckets) {
		t.Fatalf("%d slots buckets for %d envelope buckets", len(dto.Slots.Buckets), len(dto.Buckets))
	}
	for i, b := range dto.Buckets {
		if b.Start.Equal(start) {
			if got := dto.Slots.Buckets[i]; got.Index != i {
				t.Fatalf("slots bucket %d has index %d", i, got.Index)
			}
			return dto.Slots.Buckets[i]
		}
	}
	t.Fatalf("no envelope bucket starts at %v", start)
	return apitypes.AnalyticsCapacitySlotsBucketDTO{}
}

func wantSlotCounts(t *testing.T, what string, b apitypes.AnalyticsCapacitySlotsBucketDTO, bucketSlots, sampled, samples int64) {
	t.Helper()
	if b.BucketSlots != bucketSlots || b.SampledSlots != sampled || b.Samples != samples {
		t.Fatalf("%s: bucket_slots %d sampled_slots %d samples %d, want %d %d %d (%+v)", what, b.BucketSlots, b.SampledSlots, b.Samples, bucketSlots, sampled, samples, b)
	}
}

func wantHistory(t *testing.T, s *apitypes.AnalyticsCapacitySlotsDTO, want *time.Time) {
	t.Helper()
	switch {
	case want == nil && s.HistoryStart != nil:
		t.Fatalf("history_start = %q, want null", *s.HistoryStart)
	case want != nil && (s.HistoryStart == nil || *s.HistoryStart != want.UTC().Format(time.RFC3339Nano)):
		var got any
		if s.HistoryStart != nil {
			got = *s.HistoryStart
		}
		t.Fatalf("history_start = %v, want %s", got, want.UTC().Format(time.RFC3339Nano))
	}
}

func slotsJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func slotsTP(t time.Time) *time.Time { return &t }

// The PRD's steady worker, read through the owner route, the admin user=<uuid> route and the admin
// all-users route: one worker with 4 slots and 2 ordinary runs active in every sample of a UTC day.
func TestAnalyticsCapacitySlotsSteadyWorkerLiveDB(t *testing.T) {
	const year = 2080
	f := newCapFixture(t, year, true)
	admin, owner := f.user(true), f.user(false)
	day := slotsDayAt(year, time.June, 10)
	f.slotsSeries(uuid.New(), owner, day, day.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})

	dto := f.capOwner(owner, "?window=7d")
	bk := slotsBucketAt(t, dto, day)
	wantSlotCounts(t, "steady day", bk, 288, 288, 288)
	wantFloat(t, "online_slots", bk.OnlineSlots, 4)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 2)
	wantFloat(t, "cross_check_lane_active", bk.CrossCheckLaneActive, 0)
	wantFloat(t, "chat_active", bk.ChatActive, 0)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 50)
	if bk.OnlineSlotsReason != nil || bk.OccupancyReason != nil || bk.SlotUsePctReason != nil || bk.StaleOrOffline != 0 ||
		bk.Excluded != (apitypes.AnalyticsCapacitySlotsExcludedDTO{}) {
		t.Fatalf("a fully measured day carries reasons or exclusions: %+v", bk)
	}
	s := dto.Slots
	if s.TimeBasis != "sampled_5m" || s.OutsideCalendar || s.OutsideCalendarSamples != 0 || s.EphemeralSamples != 0 || s.IsolatedLaneSamples != 0 {
		t.Fatalf("window fields = %+v", s)
	}
	wantHistory(t, s, &day)
	if s.EffectiveScope.User != owner.String() || len(s.EffectiveScope.UnattributedSelectors) != 0 || s.EffectiveScope.Reason != nil {
		t.Fatalf("effective scope = %+v", s.EffectiveScope)
	}
	// The days around the sample day: before the first sample, then plain gaps; the final
	// partial day [00:00, 12:00) holds 144 points.
	wantNoValues(t, slotsBucketAt(t, dto, slotsDayAt(year, time.June, 9)), "before_first_sample")
	wantNoValues(t, slotsBucketAt(t, dto, slotsDayAt(year, time.June, 11)), "no_samples")
	last := slotsBucketAt(t, dto, slotsDayAt(year, time.June, 15))
	wantNoValues(t, last, "no_samples")
	wantSlotCounts(t, "final partial day", last, 144, 0, 0)

	byAdminUser := f.capAdmin(admin, "?window=7d&user="+owner.String())
	byAll := f.capAdmin(admin, "?window=7d")
	if byAdminUser.Slots == nil || byAll.Slots == nil {
		t.Fatal("an admin route lacks slots")
	}
	want := slotsJSON(t, s.Buckets)
	if got := slotsJSON(t, byAdminUser.Slots.Buckets); got != want {
		t.Fatalf("admin user=<uuid> buckets differ from the owner route:\n got  %.300s\n want %.300s", got, want)
	}
	if got := slotsJSON(t, byAll.Slots.Buckets); got != want {
		t.Fatalf("admin all-users buckets differ for a single-user database:\n got  %.300s\n want %.300s", got, want)
	}
	if byAdminUser.Slots.EffectiveScope.User != owner.String() || byAll.Slots.EffectiveScope.User != "all" {
		t.Fatalf("admin scopes = %q and %q", byAdminUser.Slots.EffectiveScope.User, byAll.Slots.EffectiveScope.User)
	}
}

// Offline for half the day but still sampled: coverage stays 288/288 and online_slots is 2.
func TestAnalyticsCapacitySlotsOfflineHalfDayLiveDB(t *testing.T) {
	const year = 2081
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	noon := day.Add(12 * time.Hour)
	w := uuid.New()
	f.slotsSeries(w, owner, day, noon, slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})
	f.slotsSeries(w, owner, noon, day.AddDate(0, 0, 1), slotsSeed{Fresh: "offline", Cap: slotsCapOf(4)})

	bk := slotsBucketAt(t, f.capOwner(owner, "?window=7d"), day)
	wantSlotCounts(t, "half-offline day", bk, 288, 288, 288)
	wantFloat(t, "online_slots", bk.OnlineSlots, 2)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 1)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 50)
	if bk.StaleOrOffline != 144 {
		t.Fatalf("stale_or_offline = %d, want 144", bk.StaleOrOffline)
	}
}

// An unavailable online sample adds its cap to online_slots, is out of slot_use_pct and counts in
// excluded.unattributed.
func TestAnalyticsCapacitySlotsUnattributedSampleLiveDB(t *testing.T) {
	const year = 2082
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	f.slotsSeries(uuid.New(), owner, day, day.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})
	f.slotsSeries(uuid.New(), owner, day, day.Add(100*5*time.Minute), slotsSeed{Cap: slotsCapOf(8), Unavailable: true})

	bk := slotsBucketAt(t, f.capOwner(owner, "?window=7d"), day)
	wantSlotCounts(t, "unattributed day", bk, 288, 288, 388)
	// (288*4 + 100*8) / 288 over every capacity point.
	wantFloat(t, "online_slots", bk.OnlineSlots, 6.777778)
	// The 188 points without the unavailable sample are the use points.
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 2)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 50)
	if bk.Excluded.Unattributed != 100 || bk.Excluded.OccupancyUnknownSlots != 100 || bk.Excluded.CapacityUnknownSlots != 0 || bk.Excluded.UnknownCap != 0 {
		t.Fatalf("excluded = %+v", bk.Excluded)
	}
}

// Samples before the calendar start are disclosed and never bucketed, with runs and without any.
func TestAnalyticsCapacitySlotsOutsideCalendarWithRunsLiveDB(t *testing.T) {
	const year = 2083
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "slotsout")
	f.capRun(owner, repo, "issue", "claude", f.now.AddDate(0, 0, -20), f.now.AddDate(0, 0, -20).Add(time.Hour), 0)
	cal := f.capOwner(owner, "?window=all")
	if cal.HistoryStart == nil || cal.BucketWidthDays != 7 || len(cal.Buckets) < 3 {
		t.Fatalf("calendar = history %v width %d buckets %d", cal.HistoryStart, cal.BucketWidthDays, len(cal.Buckets))
	}
	mon := *cal.HistoryStart
	if cal.Slots == nil || cal.Slots.OutsideCalendar || cal.Slots.OutsideCalendarSamples != 0 || cal.Slots.HistoryStart != nil {
		t.Fatalf("with no samples: %+v", cal.Slots)
	}
	for i, b := range cal.Slots.Buckets {
		if b.OnlineSlots != nil || b.OnlineSlotsReason == nil || *b.OnlineSlotsReason != "no_samples" {
			t.Fatalf("bucket %d of a sample-free scope = %+v, want no_samples", i, b)
		}
	}

	w := uuid.New()
	before := mon.AddDate(0, 0, -1)
	f.slotsSeries(w, owner, before, before.Add(30*time.Minute), slotsSeed{Cap: slotsCapOf(2)}) // 6 points before the calendar
	inside := mon.AddDate(0, 0, 1)
	f.slotsSeries(w, owner, inside, inside.Add(time.Hour), slotsSeed{Cap: slotsCapOf(4), Ordinary: 1}) // 12 points in bucket 0

	dto := f.capOwner(owner, "?window=all")
	s := dto.Slots
	if !s.OutsideCalendar || s.OutsideCalendarSamples != 6 {
		t.Fatalf("outside = %v %d, want true 6", s.OutsideCalendar, s.OutsideCalendarSamples)
	}
	wantHistory(t, s, &before)
	if !dto.HistoryStart.Equal(mon) {
		t.Fatalf("envelope history_start moved to %v, want the unchanged calendar start %v", dto.HistoryStart, mon)
	}
	var sampled, samples int64
	for _, b := range s.Buckets {
		sampled += b.SampledSlots
		samples += b.Samples
	}
	if sampled != 12 || samples != 12 {
		t.Fatalf("the buckets hold %d sampled slots and %d samples, want only the 12 inside the calendar", sampled, samples)
	}
	first := s.Buckets[0]
	wantSlotCounts(t, "first week", first, 2016, 12, 12)
	wantFloat(t, "online_slots", first.OnlineSlots, 4)
	wantFloat(t, "slot_use_pct", first.SlotUsePct, 25)
	wantNoValues(t, s.Buckets[1], "no_samples")
}

// An owner with samples and no runs gets no buckets and the count; a sample at a grid point equal
// to the request clock is not read.
func TestAnalyticsCapacitySlotsSamplesWithoutRunsLiveDB(t *testing.T) {
	const year = 2084
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	if f.now.Minute()%5 != 0 || f.now.Second() != 0 {
		t.Fatalf("the fixture clock %v is off the five-minute grid", f.now)
	}
	w := uuid.New()
	f.slotsSeries(w, owner, f.now.Add(-10*time.Minute), f.now, slotsSeed{Cap: slotsCapOf(4)})         // two points before now
	f.slotsSeries(w, owner, f.now, f.now.Add(10*time.Minute), slotsSeed{Cap: slotsCapOf(4), Chat: 1}) // now and now+5m

	dto := f.capOwner(owner, "?window=all")
	if len(dto.Buckets) != 0 || dto.Slots == nil || dto.Slots.Buckets == nil || len(dto.Slots.Buckets) != 0 {
		t.Fatalf("calendar %d buckets, slots %+v: want an empty calendar and an empty bucket list", len(dto.Buckets), dto.Slots)
	}
	if !dto.Slots.OutsideCalendar || dto.Slots.OutsideCalendarSamples != 2 {
		t.Fatalf("outside = %v %d, want true 2 (the sample at now is not counted)", dto.Slots.OutsideCalendar, dto.Slots.OutsideCalendarSamples)
	}
	wantHistory(t, dto.Slots, slotsTP(f.now.Add(-10*time.Minute)))

	// A day window has buckets, so nothing is outside the calendar.
	day := f.capOwner(owner, "?window=7d")
	if day.Slots.OutsideCalendar || day.Slots.OutsideCalendarSamples != 0 {
		t.Fatalf("7d window outside = %v %d", day.Slots.OutsideCalendar, day.Slots.OutsideCalendarSamples)
	}
}

// A gap after the first sample is no_samples with null values, never 0.
func TestAnalyticsCapacitySlotsGapBucketLiveDB(t *testing.T) {
	const year = 2085
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	w := uuid.New()
	for _, d := range []int{9, 11} {
		day := slotsDayAt(year, time.June, d)
		f.slotsSeries(w, owner, day, day.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 1})
	}
	dto := f.capOwner(owner, "?window=7d")
	gap := slotsBucketAt(t, dto, slotsDayAt(year, time.June, 10))
	wantNoValues(t, gap, "no_samples")
	wantSlotCounts(t, "gap day", gap, 288, 0, 0)
	for _, d := range []int{9, 11} {
		wantFloat(t, "online_slots", slotsBucketAt(t, dto, slotsDayAt(year, time.June, d)).OnlineSlots, 4)
	}
}

// Stale or offline samples are sampled and add 0 capacity, not "no samples".
func TestAnalyticsCapacitySlotsStaleOrOfflineOnlyLiveDB(t *testing.T) {
	const year = 2086
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	noon := day.Add(12 * time.Hour)
	w := uuid.New()
	f.slotsSeries(w, owner, day, noon, slotsSeed{Fresh: "stale", Cap: slotsCapOf(4)})
	f.slotsSeries(w, owner, noon, day.AddDate(0, 0, 1), slotsSeed{Fresh: "offline", Unavailable: true})

	bk := slotsBucketAt(t, f.capOwner(owner, "?window=7d"), day)
	wantSlotCounts(t, "stale and offline day", bk, 288, 288, 288)
	wantFloat(t, "online_slots", bk.OnlineSlots, 0)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 0)
	if bk.SlotUsePct != nil {
		t.Fatalf("slot_use_pct = %v, want null", *bk.SlotUsePct)
	}
	wantReason(t, "slot_use_pct_reason", bk.SlotUsePctReason, "zero_denominator")
	if bk.StaleOrOffline != 288 || bk.OnlineSlotsReason != nil || bk.OccupancyReason != nil {
		t.Fatalf("bucket = %+v", bk)
	}
}

// The only online sample has an unknown cap.
func TestAnalyticsCapacitySlotsUnknownCapLiveDB(t *testing.T) {
	const year = 2087
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	f.slotsSeries(uuid.New(), owner, day, day.Add(5*time.Minute), slotsSeed{Cap: nil, Ordinary: 3})

	bk := slotsBucketAt(t, f.capOwner(owner, "?window=7d"), day)
	wantSlotCounts(t, "unknown cap", bk, 288, 1, 1)
	if bk.OnlineSlots != nil || bk.OrdinaryOccupancy != nil || bk.SlotUsePct != nil {
		t.Fatalf("values = %+v, want all null", bk)
	}
	wantReason(t, "online_slots_reason", bk.OnlineSlotsReason, "no_capacity_samples")
	wantReason(t, "occupancy_reason", bk.OccupancyReason, "no_use_samples")
	wantReason(t, "slot_use_pct_reason", bk.SlotUsePctReason, "no_use_samples")
	if bk.Excluded.CapacityUnknownSlots != 1 || bk.Excluded.UnknownCap != 1 || bk.Excluded.OccupancyUnknownSlots != 1 {
		t.Fatalf("excluded = %+v", bk.Excluded)
	}
}

// With retention on, a bucket wholly older than the horizon is outside_retention with null values
// and its observed counters, whether it is empty or still has samples.
func TestAnalyticsCapacitySlotsRetentionLiveDB(t *testing.T) {
	const year = 2088
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	f.slotsSeries(uuid.New(), owner, day, day.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})
	deps := f.h.analyticsDeps
	deps.historyRetention = 72 * time.Hour // horizon: June 12, 12:00
	t.Cleanup(func() { deps.historyRetention = 0 })

	dto := f.capOwner(owner, "?window=7d")
	empty := slotsBucketAt(t, dto, slotsDayAt(year, time.June, 9))
	wantNoValues(t, empty, "outside_retention")
	wantSlotCounts(t, "empty old day", empty, 288, 0, 0)
	lingering := slotsBucketAt(t, dto, day)
	wantNoValues(t, lingering, "outside_retention")
	wantSlotCounts(t, "old day with samples", lingering, 288, 288, 288)
	wantNoValues(t, slotsBucketAt(t, dto, slotsDayAt(year, time.June, 11)), "outside_retention")
	wantNoValues(t, slotsBucketAt(t, dto, slotsDayAt(year, time.June, 12)), "no_samples")
	wantHistory(t, dto.Slots, &day)

	deps.historyRetention = 0
	off := f.capOwner(owner, "?window=7d")
	wantFloat(t, "online_slots with retention off", slotsBucketAt(t, off, day).OnlineSlots, 4)
	wantNoValues(t, slotsBucketAt(t, off, slotsDayAt(year, time.June, 9)), "before_first_sample")
}

// A fixed window whose only samples are at or after the clock: no_samples everywhere (never
// before_first_sample) and no history_start.
func TestAnalyticsCapacitySlotsOnlyFutureSamplesLiveDB(t *testing.T) {
	const year = 2089
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	w := uuid.New()
	f.slotsSeries(w, owner, f.now, f.now.Add(time.Hour), slotsSeed{Cap: slotsCapOf(4)})
	dto := f.capOwner(owner, "?window=7d")
	if len(dto.Slots.Buckets) != 7 {
		t.Fatalf("%d slots buckets", len(dto.Slots.Buckets))
	}
	for i, b := range dto.Slots.Buckets {
		wantNoValues(t, b, "no_samples")
		if b.SampledSlots != 0 || b.Samples != 0 {
			t.Fatalf("bucket %d counts a sample at or after now: %+v", i, b)
		}
	}
	wantHistory(t, dto.Slots, nil)
	if dto.Slots.OutsideCalendar {
		t.Fatal("outside_calendar is true")
	}
}

// Owner A, admin user=<A> and admin all-users read three different scopes; B's workers never reach A.
func TestAnalyticsCapacitySlotsScopeIsolationLiveDB(t *testing.T) {
	const year = 2090
	f := newCapFixture(t, year, true)
	admin, a, b := f.user(true), f.user(false), f.user(false)
	repoA, _ := f.repoOwnedBy(a, "slotsa")
	f.capRun(a, repoA, "issue", "claude", f.now.AddDate(0, 0, -20), f.now.AddDate(0, 0, -20).Add(time.Hour), 0)
	mon := *f.capOwner(a, "?window=all").HistoryStart

	wa, wb := uuid.New(), uuid.New()
	day8, day10 := slotsDayAt(year, time.June, 8), slotsDayAt(year, time.June, 10)
	f.slotsSeries(wa, a, day10, day10.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})
	f.slotsSeries(wb, b, day8, day8.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(8), Ordinary: 8})
	f.slotsSeries(wb, b, day10, day10.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(8), Ordinary: 8})
	// Before A's calendar: six of A's points and nine of B's.
	preA, preB := mon.AddDate(0, 0, -3), mon.AddDate(0, 0, -5) // B sampled earlier than A
	f.slotsSeries(wa, a, preA, preA.Add(30*time.Minute), slotsSeed{Cap: slotsCapOf(1)})
	f.slotsSeries(wb, b, preB, preB.Add(45*time.Minute), slotsSeed{Cap: slotsCapOf(1)})

	t.Run("owner A and admin user=A are the same scope", func(t *testing.T) {
		own := f.capOwner(a, "?window=7d")
		adm := f.capAdmin(admin, "?window=7d&user="+a.String())
		bk := slotsBucketAt(t, own, day10)
		wantFloat(t, "A online_slots", bk.OnlineSlots, 4)
		wantFloat(t, "A ordinary_occupancy", bk.OrdinaryOccupancy, 2)
		wantFloat(t, "A slot_use_pct", bk.SlotUsePct, 50)
		// A's earliest sample (before its calendar) precedes June 9, so that day is a gap, not
		// "before the first sample"; B's earlier samples are not A's.
		wantNoValues(t, slotsBucketAt(t, own, slotsDayAt(year, time.June, 9)), "no_samples")
		wantHistory(t, own.Slots, &preA)
		if slotsJSON(t, own.Slots) != slotsJSON(t, adm.Slots) {
			t.Fatalf("admin user=<A> slots differ from the owner route:\n owner %.400s\n admin %.400s", slotsJSON(t, own.Slots), slotsJSON(t, adm.Slots))
		}
	})
	t.Run("admin user=B reads only B", func(t *testing.T) {
		dto := f.capAdmin(admin, "?window=7d&user="+b.String())
		bk := slotsBucketAt(t, dto, day10)
		wantFloat(t, "B online_slots", bk.OnlineSlots, 8)
		wantFloat(t, "B slot_use_pct", bk.SlotUsePct, 100)
		wantHistory(t, dto.Slots, &preB)
	})
	t.Run("admin all-users includes both", func(t *testing.T) {
		dto := f.capAdmin(admin, "?window=7d")
		bk := slotsBucketAt(t, dto, day10)
		wantSlotCounts(t, "all users", bk, 288, 288, 576)
		wantFloat(t, "all online_slots", bk.OnlineSlots, 12)
		wantFloat(t, "all ordinary_occupancy", bk.OrdinaryOccupancy, 10)
		wantFloat(t, "all slot_use_pct", bk.SlotUsePct, 83.333333)
		wantHistory(t, dto.Slots, &preB) // the earliest sample of either user
		if dto.Slots.EffectiveScope.User != "all" {
			t.Fatalf("scope user = %q", dto.Slots.EffectiveScope.User)
		}
	})
	t.Run("the outside count is per scope", func(t *testing.T) {
		own := f.capOwner(a, "?window=all")
		adm := f.capAdmin(admin, "?window=all&user="+a.String())
		for name, s := range map[string]*apitypes.AnalyticsCapacitySlotsDTO{"owner": own.Slots, "admin": adm.Slots} {
			if !s.OutsideCalendar || s.OutsideCalendarSamples != 6 {
				t.Fatalf("%s: outside = %v %d, want true 6 (B's nine are not A's)", name, s.OutsideCalendar, s.OutsideCalendarSamples)
			}
		}
	})
}

// A day bucket that is 23 hours long under tz=Europe/Berlin holds 276 grid points.
func TestAnalyticsCapacitySlotsDSTBucketLiveDB(t *testing.T) {
	const year = 2091
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("no Europe/Berlin zone data: %v", err)
	}
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	var dstStart, dstEnd time.Time
	for d := 20; d <= 31; d++ {
		s := time.Date(year, time.March, d, 0, 0, 0, 0, berlin)
		if e := time.Date(year, time.March, d+1, 0, 0, 0, 0, berlin); e.Sub(s) == 23*time.Hour {
			dstStart, dstEnd = s, e
		}
	}
	if dstStart.IsZero() {
		t.Fatalf("no 23-hour Berlin day in March %d", year)
	}
	f.slotsSeries(uuid.New(), owner, dstStart, dstEnd, slotsSeed{Cap: slotsCapOf(4), Ordinary: 1})

	dto := f.capOwner(owner, "?window=90d&tz=Europe/Berlin")
	bk := slotsBucketAt(t, dto, dstStart)
	wantSlotCounts(t, "spring-forward day", bk, 276, 276, 276)
	wantFloat(t, "online_slots", bk.OnlineSlots, 4)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 25)
	for i, b := range dto.Buckets {
		if got := dto.Slots.Buckets[i].BucketSlots; b.End.Sub(b.Start) == 24*time.Hour && got != 288 {
			t.Fatalf("a 24-hour bucket %d has bucket_slots %d, want 288", i, got)
		}
	}
	// The wall-clock bucket before and after, so the transition is neither double counted nor lost.
	wantNoValues(t, slotsBucketAt(t, dto, dstEnd), "no_samples")
}

// The final partial bucket holds the grid points strictly before the request clock.
func TestAnalyticsCapacitySlotsPartialFinalBucketLiveDB(t *testing.T) {
	const year = 2092
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	f.now = time.Date(year, time.June, 15, 12, 7, 0, 0, time.UTC)
	today := slotsDayAt(year, time.June, 15)
	// Points 00:00 .. 12:15; 12:10 and 12:15 are at or after now, 12:05 is the last one before it.
	f.slotsSeries(uuid.New(), owner, today, time.Date(year, time.June, 15, 12, 20, 0, 0, time.UTC), slotsSeed{Cap: slotsCapOf(4), Ordinary: 1})

	dto := f.capOwner(owner, "?window=7d")
	last := slotsBucketAt(t, dto, today)
	wantSlotCounts(t, "partial day", last, 146, 146, 146)
	wantFloat(t, "online_slots", last.OnlineSlots, 4)
	wantHistory(t, dto.Slots, &today)
}

// Ephemeral and isolated-lane workers are in the series and their samples are disclosed.
func TestAnalyticsCapacitySlotsEphemeralAndIsolatedDisclosureLiveDB(t *testing.T) {
	const year = 2093
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	end := day.AddDate(0, 0, 1)
	f.slotsSeries(uuid.New(), owner, day, end, slotsSeed{Cap: slotsCapOf(4), Ordinary: 1})
	f.slotsSeries(uuid.New(), owner, day, day.Add(10*5*time.Minute), slotsSeed{Cap: slotsCapOf(2), Ephemeral: true})
	f.slotsSeries(uuid.New(), owner, day, day.Add(20*5*time.Minute), slotsSeed{Cap: slotsCapOf(2), Isolated: true})

	dto := f.capOwner(owner, "?window=7d")
	bk := slotsBucketAt(t, dto, day)
	wantSlotCounts(t, "disclosure day", bk, 288, 288, 288+30)
	// (288*4 + 10*2 + 20*2) / 288.
	wantFloat(t, "online_slots", bk.OnlineSlots, 4.208333)
	if dto.Slots.EphemeralSamples != 10 || dto.Slots.IsolatedLaneSamples != 20 {
		t.Fatalf("ephemeral %d isolated %d, want 10 and 20", dto.Slots.EphemeralSamples, dto.Slots.IsolatedLaneSamples)
	}
}

// slot_use_pct is never clamped: five ordinary runs on four slots is 125.
func TestAnalyticsCapacitySlotsOverCapLiveDB(t *testing.T) {
	const year = 2094
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	day := slotsDayAt(year, time.June, 10)
	f.slotsSeries(uuid.New(), owner, day, day.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 5, CrossCheck: 1, Chat: 3})

	bk := slotsBucketAt(t, f.capOwner(owner, "?window=7d"), day)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 125)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 5)
	wantFloat(t, "cross_check_lane_active", bk.CrossCheckLaneActive, 1)
	wantFloat(t, "chat_active", bk.ChatActive, 3)
}

// Repo, harness and kind cannot partition worker samples: they are listed and change no value.
func TestAnalyticsCapacitySlotsSelectorsLiveDB(t *testing.T) {
	const year = 2095
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "slotssel")
	day := slotsDayAt(year, time.June, 10)
	f.slotsSeries(uuid.New(), owner, day, day.AddDate(0, 0, 1), slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})

	plain := f.capOwner(owner, "?window=7d")
	sel := f.capOwner(owner, "?window=7d&repo="+repo.String()+"&harness=claude&kind=issue")
	if want := []string{"repo", "harness", "kind"}; strings.Join(sel.Slots.EffectiveScope.UnattributedSelectors, ",") != strings.Join(want, ",") {
		t.Fatalf("selectors = %v, want %v", sel.Slots.EffectiveScope.UnattributedSelectors, want)
	}
	wantReason(t, "effective_scope.reason", sel.Slots.EffectiveScope.Reason, "worker_samples_not_attributable")
	if plain.Slots.EffectiveScope.Reason != nil || plain.Slots.EffectiveScope.UnattributedSelectors == nil || len(plain.Slots.EffectiveScope.UnattributedSelectors) != 0 {
		t.Fatalf("plain scope = %+v", plain.Slots.EffectiveScope)
	}
	if slotsJSON(t, plain.Slots.Buckets) != slotsJSON(t, sel.Slots.Buckets) {
		t.Fatal("a selector changed the sampled slot values")
	}
}

// The slots statement alone runs under force_custom_plan: the hook sees it before the statement, and
// the gauge savepoints that follow see the snapshot's default again.
func TestAnalyticsCapacitySlotsForceCustomPlanOnlyForTheStatementLiveDB(t *testing.T) {
	const year = 2096
	f := newCapFixture(t, year, false)
	owner := f.user(false)
	deps := f.h.analyticsDeps
	var base string
	if err := f.pool.QueryRow(context.Background(), `SELECT current_setting('plan_cache_mode')`).Scan(&base); err != nil {
		t.Fatal(err)
	}
	if base == "force_custom_plan" {
		t.Fatalf("the database default is already %q; the test cannot tell the difference", base)
	}
	read := func(ctx context.Context, db store.DBTX) (string, error) {
		var v string
		err := db.QueryRow(ctx, `SELECT current_setting('plan_cache_mode')`).Scan(&v)
		return v, err
	}
	var atSlots string
	var atGauges []string
	deps.beforeSlots = func(ctx context.Context, db store.DBTX) error {
		v, err := read(ctx, db)
		atSlots = v
		return err
	}
	deps.beforeGauge = func(ctx context.Context, db store.DBTX, _ string) error {
		v, err := read(ctx, db)
		atGauges = append(atGauges, v)
		return err
	}
	t.Cleanup(func() { deps.beforeSlots, deps.beforeGauge = nil, nil })

	f.capOwner(owner, "?window=7d")
	if atSlots != "force_custom_plan" {
		t.Fatalf("plan_cache_mode before the slots statement = %q, want force_custom_plan", atSlots)
	}
	if len(atGauges) != 2 {
		t.Fatalf("%d gauge hooks ran, want 2", len(atGauges))
	}
	for i, v := range atGauges {
		if v != base {
			t.Fatalf("plan_cache_mode in gauge savepoint %d = %q, want the snapshot default %q", i, v, base)
		}
	}

	t.Run("a failing hook fails the request", func(t *testing.T) {
		deps.beforeSlots = func(context.Context, store.DBTX) error { return errors.New("boom") }
		if rec := f.cookie(owner, "/api/analytics/capacity?window=7d"); rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d %s, want 500", rec.Code, rec.Body.String())
		}
	})
}

// scPublishRetention builds the capacity section from AllTimeSections(retention) in one RunBuild and
// publishes it at f.now.
func scPublishRetention(t *testing.T, f *anFixture, retention time.Duration) []store.AnalyticsPrecomputedDoc {
	t.Helper()
	var build func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error)
	for _, sec := range AllTimeSections(retention) {
		if sec.Name == analytics.SectionCapacity {
			build = sec.Build
		}
	}
	if build == nil {
		t.Fatal("the registry has no capacity section")
	}
	sess := apOpenSession(t, f)
	var docs []store.AnalyticsPrecomputedDoc
	var counter int64
	err := sess.RunBuild(context.Background(), func(ctx context.Context, s *store.AnalyticsSnapshot, c int64) error {
		counter = c
		var berr error
		docs, berr = build(ctx, s, f.now)
		return berr
	})
	if err != nil {
		t.Fatalf("build capacity: %v", err)
	}
	if err := sess.Publish(context.Background(), analytics.SectionCapacity, counter, f.now, docs); err != nil {
		t.Fatalf("publish capacity: %v", err)
	}
	apCloseOK(t, sess)
	return docs
}

// With samples and a retention horizon on both sides, the stored all-time Capacity document equals
// the live route's body byte for byte (apart from the gauges and snapshot members), outside_calendar
// counts both users' early samples and a lingering old week is outside_retention.
func TestAllTimeStoredBytesMatchLiveRouteWithSlotsLiveDB(t *testing.T) {
	const year = 2097
	const retention = 30 * 24 * time.Hour
	f := newCapFixture(t, year, true)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	scReset(t, f)
	admin := f.user(true)
	u1, u2 := f.user(false), f.user(false)
	r1, _ := f.repoOwnedBy(u1, "slotsst1")
	r2, _ := f.repoOwnedBy(u2, "slotsst2")
	f.capRun(u1, r1, "issue", "claude", f.now.AddDate(0, 0, -40), f.now.AddDate(0, 0, -40).Add(time.Hour), 0)
	f.capRun(u2, r2, "issue", "codex", f.now.AddDate(0, 0, -10), f.now.AddDate(0, 0, -10).Add(time.Hour), 0)
	mon := *f.capAdmin(admin, "?user="+u1.String()+"&window=all").HistoryStart

	w1, w2, w3 := uuid.New(), uuid.New(), uuid.New()
	pre1, pre2 := mon.AddDate(0, 0, -3), mon.AddDate(0, 0, -2)
	f.slotsSeries(w1, u1, pre1, pre1.Add(time.Hour), slotsSeed{Cap: slotsCapOf(1)})      // 12 before the calendar
	f.slotsSeries(w2, u2, pre2, pre2.Add(25*time.Minute), slotsSeed{Cap: slotsCapOf(1)}) // 5 before the calendar
	old := mon.AddDate(0, 0, 1)
	f.slotsSeries(w1, u1, old, old.Add(30*time.Minute), slotsSeed{Cap: slotsCapOf(4), Ordinary: 1}) // old week, still stored
	recent := f.now.AddDate(0, 0, -3)
	f.slotsSeries(w1, u1, recent, recent.Add(2*time.Hour), slotsSeed{Cap: slotsCapOf(4), Ordinary: 2})
	f.slotsSeries(w2, u2, recent, recent.Add(2*time.Hour), slotsSeed{Cap: slotsCapOf(8), Ordinary: 4, Ephemeral: true})
	f.slotsSeries(w3, u2, recent, recent.Add(time.Hour), slotsSeed{Cap: slotsCapOf(2), Unavailable: true, Isolated: true})

	deps := f.h.analyticsDeps
	deps.historyRetention = retention
	t.Cleanup(func() { deps.historyRetention = 0 })

	// The live body, computed in one snapshot at f.now.
	req, msg := parseAnalyticsRequest(allTimeVariants(analytics.SectionCapacity)[0].query, true, analytics.SectionCapacity, uuid.Nil, true)
	if msg != "" || !req.precomputed {
		t.Fatalf("parse %q precomputed=%v", msg, req.precomputed)
	}
	var live []byte
	if err := store.RunAnalyticsSnapshot(context.Background(), f.pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		live = scLive(t, f, ctx, s, req, f.now)
		return nil
	}); err != nil {
		t.Fatalf("live snapshot: %v", err)
	}

	docs := scPublishRetention(t, f, retention)
	if len(docs) != 1 {
		t.Fatalf("%d capacity documents, want 1", len(docs))
	}
	rec := f.cookie(admin, "/api/admin/analytics/capacity?window=all")
	if rec.Code != http.StatusOK {
		t.Fatalf("served %d %.300s", rec.Code, rec.Body.String())
	}
	served := scWithoutMembers(t, rec.Body.Bytes(), "gauges", "snapshot")
	if want := scWithoutMembers(t, live, "gauges"); !bytes.Equal(served, want) {
		n := 0
		for n < len(served) && n < len(want) && served[n] == want[n] {
			n++
		}
		t.Fatalf("stored differs from live at byte %d\n served: %.160s\n live:   %.160s", n, served[max(0, n-60):], want[max(0, n-60):])
	}

	dto, _ := scDecodeCapacity(t, rec)
	s := dto.Slots
	if s == nil || len(s.Buckets) != len(dto.Buckets) || len(s.Buckets) < 5 {
		t.Fatalf("stored slots = %+v for %d envelope buckets", s, len(dto.Buckets))
	}
	if s.EffectiveScope.User != "all" || !s.OutsideCalendar || s.OutsideCalendarSamples != 17 {
		t.Fatalf("scope %q outside %v %d, want all true 17 (both users' early samples)", s.EffectiveScope.User, s.OutsideCalendar, s.OutsideCalendarSamples)
	}
	wantHistory(t, s, &pre1)
	if s.EphemeralSamples != 24 || s.IsolatedLaneSamples != 12 {
		t.Fatalf("ephemeral %d isolated %d, want 24 and 12", s.EphemeralSamples, s.IsolatedLaneSamples)
	}
	oldBucket := s.Buckets[0]
	wantNoValues(t, oldBucket, "outside_retention")
	if oldBucket.SampledSlots != 6 || oldBucket.Samples != 6 {
		t.Fatalf("the old week keeps its observed counters: %+v", oldBucket)
	}
	recentBucket := slotsBucketContaining(t, dto, recent)
	if recentBucket.OnlineSlots == nil || recentBucket.SlotUsePct == nil || recentBucket.Excluded.Unattributed != 12 {
		t.Fatalf("the recent week is measured with an unattributed point: %+v", recentBucket)
	}

	// Sensitivity: the same build without a horizon measures the old week.
	var noRetention []store.AnalyticsPrecomputedDoc
	err := store.RunAnalyticsSnapshot(context.Background(), f.pool, func(ctx context.Context, snap *store.AnalyticsSnapshot) error {
		var berr error
		noRetention, berr = buildAllTimeDocs(ctx, snap, f.now, analytics.SectionCapacity, 0)
		return berr
	})
	if err != nil {
		t.Fatal(err)
	}
	var plain apitypes.AnalyticsCapacityDTO
	if err := json.Unmarshal(noRetention[0].Document, &plain); err != nil {
		t.Fatal(err)
	}
	if plain.Slots == nil || plain.Slots.Buckets[0].OnlineSlots == nil {
		t.Fatalf("a build without retention must measure the old week: %+v", plain.Slots)
	}
	if bytes.Equal(noRetention[0].Document, docs[0].Document) {
		t.Fatal("the retention horizon did not reach the stored build")
	}
}

// slotsBucketContaining returns the slots bucket whose envelope range holds at.
func slotsBucketContaining(t *testing.T, dto apitypes.AnalyticsCapacityDTO, at time.Time) apitypes.AnalyticsCapacitySlotsBucketDTO {
	t.Helper()
	for i, b := range dto.Buckets {
		if !at.Before(b.Start) && at.Before(b.End) {
			return dto.Slots.Buckets[i]
		}
	}
	t.Fatalf("no envelope bucket holds %v", at)
	return apitypes.AnalyticsCapacitySlotsBucketDTO{}
}

// A stored Capacity document with non-empty slots is completed with live gauges: slots stays before
// not_tracked, gauges is the last stored member, and a gauge change leaves every stored byte alone.
func TestAllTimeCapacityLiveGaugesWithSlotsLiveDB(t *testing.T) {
	const year = 2098
	f := newCapFixture(t, year, true)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	scReset(t, f)
	admin, u := f.user(true), f.user(false)
	repo, _ := f.repoOwnedBy(u, "slotsgauge")
	f.capRun(u, repo, "issue", "claude", f.now.AddDate(0, 0, -20), f.now.AddDate(0, 0, -20).Add(time.Hour), 0)
	day := f.now.AddDate(0, 0, -2).Truncate(24 * time.Hour)
	f.slotsSeries(uuid.New(), u, day, day.Add(3*time.Hour), slotsSeed{Cap: slotsCapOf(4), Ordinary: 3})
	tok := f.anthropicToken(u, "tok", true, 10, f.now.Add(-time.Minute))
	scPublishRetention(t, f, 0)
	const path = "/api/admin/analytics/capacity?window=all"

	first := f.cookie(admin, path)
	dto, meta := scDecodeCapacity(t, first)
	if !meta.GeneratedAt.Equal(f.now) || meta.Stale {
		t.Fatalf("snapshot meta %+v", meta)
	}
	bk := slotsBucketContaining(t, dto, day)
	if bk.OnlineSlots == nil || *bk.OnlineSlots <= 0 || bk.SampledSlots != 36 {
		t.Fatalf("stored slots bucket = %+v, want measured with 36 sampled points", bk)
	}
	body := first.Body.String()
	slots, notTracked, gauges, snapshot := strings.Index(body, `"slots"`), strings.Index(body, `"not_tracked"`), strings.LastIndex(body, `"gauges"`), strings.LastIndex(body, `"snapshot"`)
	if slots < 0 || slots > notTracked || notTracked > gauges || gauges > snapshot {
		t.Fatalf("member order slots %d not_tracked %d gauges %d snapshot %d", slots, notTracked, gauges, snapshot)
	}
	prefix := scPrefix(t, first)
	cliMustExec(t, f.pool, `UPDATE anthropic_rate_limits SET five_hour_pct = 77, seven_day_pct = 77 WHERE user_secret_id = $1`, tok)
	rec := f.cookie(admin, path)
	got, _ := scDecodeCapacity(t, rec)
	if a, ok := capAnthropicBySecret(got.Gauges.Anthropic, tok); !ok || a.Limits.FiveHour == nil || a.Limits.FiveHour.Pct != 77 {
		t.Fatalf("anthropic identity %+v (found %v), want the new 77%%", a, ok)
	}
	if !bytes.Equal(scPrefix(t, rec), prefix) {
		t.Fatal("the stored part (slots included) changed with a gauge")
	}
}
