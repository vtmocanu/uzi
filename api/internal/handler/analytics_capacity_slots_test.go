package handler

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893: the sampled worker-slot mapping and the grid count, with no database. The statement
// itself, the scoping and the stored-document path are in analytics_capacity_slots_livedb_test.go.

func slotsUTC(y int, mo time.Month, d, h, m int) time.Time {
	return time.Date(y, mo, d, h, m, 0, 0, time.UTC)
}

func TestCapacityGridPoints(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("no Europe/Berlin zone data: %v", err)
	}
	day := slotsUTC(2026, time.March, 2, 0, 0)
	far := slotsUTC(2030, time.January, 1, 0, 0)
	cases := []struct {
		name            string
		start, end, now time.Time
		want            int64
	}{
		{"aligned UTC day", day, day.AddDate(0, 0, 1), far, 288},
		{"partial final bucket stops before now", day, far, slotsUTC(2026, time.March, 2, 10, 7), 122},
		{"now on a grid point is not counted", day, far, slotsUTC(2026, time.March, 2, 0, 10), 2},
		{"unaligned start rounds up to the grid", slotsUTC(2026, time.March, 2, 0, 1), slotsUTC(2026, time.March, 2, 0, 20), far, 3},
		{"start on a grid point is counted", slotsUTC(2026, time.March, 2, 0, 5), slotsUTC(2026, time.March, 2, 0, 20), far, 3},
		{"positive duration between two grid points", slotsUTC(2026, time.March, 2, 0, 1), slotsUTC(2026, time.March, 2, 0, 3), far, 0},
		{"zero-length bucket", day, day, far, 0},
		{"now at the start", day, day.AddDate(0, 0, 1), day, 0},
		{"now before the start", day, day.AddDate(0, 0, 1), day.Add(-time.Hour), 0},
		{"range across the grid origin", slotsUTC(1999, time.December, 31, 23, 58), slotsUTC(2000, time.January, 1, 0, 7), far, 2},
		{"range wholly before the grid origin", slotsUTC(1999, time.December, 31, 23, 41), slotsUTC(1999, time.December, 31, 23, 56), far, 3},
		{"spring-forward day", time.Date(2026, time.March, 29, 0, 0, 0, 0, berlin), time.Date(2026, time.March, 30, 0, 0, 0, 0, berlin), far, 276},
		{"fall-back day", time.Date(2026, time.October, 25, 0, 0, 0, 0, berlin), time.Date(2026, time.October, 26, 0, 0, 0, 0, berlin), far, 300},
		{"ordinary Berlin day", time.Date(2026, time.March, 2, 0, 0, 0, 0, berlin), time.Date(2026, time.March, 3, 0, 0, 0, 0, berlin), far, 288},
		// pgx sends now truncated to the microsecond, so a point 500ns before now is at now.
		{"now truncated to the microsecond", day, far, slotsUTC(2026, time.March, 2, 0, 5).Add(500 * time.Nanosecond), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := capacityGridPoints(tc.start, tc.end, tc.now); got != tc.want {
				t.Fatalf("capacityGridPoints(%v, %v, now %v) = %d, want %d", tc.start, tc.end, tc.now, got, tc.want)
			}
		})
	}
}

// slotsBounds is a calendar of consecutive buckets [starts[i], ends[i]) at now.
func slotsBounds(now time.Time, starts, ends []time.Time) analytics.Bounds {
	return analytics.Bounds{Now: now, BucketStarts: starts, BucketEnds: ends}
}

// slotsOneDay is the single day bucket of 2026-03-02 (UTC) seen at now, after the day ended.
func slotsOneDay() (analytics.Bounds, time.Time, time.Time) {
	start := slotsUTC(2026, time.March, 2, 0, 0)
	end := start.AddDate(0, 0, 1)
	return slotsBounds(slotsUTC(2026, time.March, 9, 12, 0), []time.Time{start}, []time.Time{end}), start, end
}

func slotsMap(t *testing.T, query string, b analytics.Bounds, rows []capacitySlotsRow, retention time.Duration) *apitypes.AnalyticsCapacitySlotsDTO {
	t.Helper()
	got, err := mapAnalyticsCapacitySlots(capacityReq(t, query, false), b, rows, retention)
	if err != nil {
		t.Fatalf("mapAnalyticsCapacitySlots: %v", err)
	}
	return got
}

func wantFloat(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %v", what, derefFloat(got), want)
	}
}

func derefFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func wantReason(t *testing.T, what string, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		var g any
		if got != nil {
			g = *got
		}
		t.Fatalf("%s = %v, want %q", what, g, want)
	}
}

func wantNoValues(t *testing.T, b apitypes.AnalyticsCapacitySlotsBucketDTO, reason string) {
	t.Helper()
	if b.OnlineSlots != nil || b.OrdinaryOccupancy != nil || b.CrossCheckLaneActive != nil || b.ChatActive != nil || b.SlotUsePct != nil {
		t.Fatalf("bucket %+v: want every value null", b)
	}
	wantReason(t, "online_slots_reason", b.OnlineSlotsReason, reason)
	wantReason(t, "occupancy_reason", b.OccupancyReason, reason)
	wantReason(t, "slot_use_pct_reason", b.SlotUsePctReason, reason)
}

// The PRD's steady worker: 4 slots, 2 ordinary active at every one of 288 points.
func TestMapCapacitySlotsSteadyWorker(t *testing.T) {
	b, _, _ := slotsOneDay()
	got := slotsMap(t, "", b, []capacitySlotsRow{{
		Idx: 1, SampledSlots: 288, CapacitySlots: 288, CapacityCapSum: 288 * 4, UseSlots: 288, UseCapSum: 288 * 4,
		UseOrdinarySum: 288 * 2, Samples: 288,
	}}, 0)
	if got.TimeBasis != "sampled_5m" || len(got.Buckets) != 1 {
		t.Fatalf("slots = %+v", got)
	}
	bk := got.Buckets[0]
	if bk.Index != 0 || bk.BucketSlots != 288 || bk.SampledSlots != 288 || bk.Samples != 288 {
		t.Fatalf("counters = %+v", bk)
	}
	wantFloat(t, "online_slots", bk.OnlineSlots, 4)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 2)
	wantFloat(t, "cross_check_lane_active", bk.CrossCheckLaneActive, 0)
	wantFloat(t, "chat_active", bk.ChatActive, 0)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 50)
	if bk.OnlineSlotsReason != nil || bk.OccupancyReason != nil || bk.SlotUsePctReason != nil {
		t.Fatalf("reasons on a fully measured bucket: %+v", bk)
	}
	if bk.Excluded != (apitypes.AnalyticsCapacitySlotsExcludedDTO{}) || bk.StaleOrOffline != 0 {
		t.Fatalf("excluded = %+v stale %d", bk.Excluded, bk.StaleOrOffline)
	}
}

// Offline for half the day but still sampled: the stale points are capacity points with cap 0.
func TestMapCapacitySlotsOfflineHalfDay(t *testing.T) {
	b, _, _ := slotsOneDay()
	got := slotsMap(t, "", b, []capacitySlotsRow{{
		Idx: 1, SampledSlots: 288, CapacitySlots: 288, CapacityCapSum: 144 * 4, UseSlots: 288, UseCapSum: 144 * 4,
		UseOrdinarySum: 144 * 2, Samples: 288, StaleOrOffline: 144,
	}}, 0)
	bk := got.Buckets[0]
	if bk.SampledSlots != 288 || bk.BucketSlots != 288 || bk.StaleOrOffline != 144 {
		t.Fatalf("coverage = %+v", bk)
	}
	wantFloat(t, "online_slots", bk.OnlineSlots, 2)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 1)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 50)
}

// An unattributed point keeps its cap in online_slots, leaves the use side, and is counted.
func TestMapCapacitySlotsUnattributedPoint(t *testing.T) {
	b, _, _ := slotsOneDay()
	got := slotsMap(t, "", b, []capacitySlotsRow{{
		Idx: 1, SampledSlots: 2, CapacitySlots: 2, CapacityCapSum: 4 + 8, UseSlots: 1, UseCapSum: 4, UseOrdinarySum: 1,
		Samples: 2, Unattributed: 1,
	}}, 0)
	bk := got.Buckets[0]
	wantFloat(t, "online_slots", bk.OnlineSlots, 6)
	wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 1)
	wantFloat(t, "slot_use_pct", bk.SlotUsePct, 25)
	if bk.Excluded.Unattributed != 1 || bk.Excluded.OccupancyUnknownSlots != 1 || bk.Excluded.CapacityUnknownSlots != 0 || bk.Excluded.UnknownCap != 0 {
		t.Fatalf("excluded = %+v", bk.Excluded)
	}
}

func TestMapCapacitySlotsEmptyPopulationReasons(t *testing.T) {
	b, _, _ := slotsOneDay()
	t.Run("stale or offline only: zero capacity, zero_denominator", func(t *testing.T) {
		bk := slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1, SampledSlots: 10, CapacitySlots: 10, UseSlots: 10, Samples: 10, StaleOrOffline: 10}}, 0).Buckets[0]
		wantFloat(t, "online_slots", bk.OnlineSlots, 0)
		wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 0)
		if bk.SlotUsePct != nil {
			t.Fatalf("slot_use_pct = %v, want null", *bk.SlotUsePct)
		}
		wantReason(t, "slot_use_pct_reason", bk.SlotUsePctReason, "zero_denominator")
		if bk.OnlineSlotsReason != nil || bk.OccupancyReason != nil {
			t.Fatalf("reasons = %v %v, want none", bk.OnlineSlotsReason, bk.OccupancyReason)
		}
	})
	t.Run("only an unknown cap: no capacity and no use", func(t *testing.T) {
		bk := slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1, SampledSlots: 1, Samples: 1, UnknownCap: 1}}, 0).Buckets[0]
		if bk.OnlineSlots != nil || bk.OrdinaryOccupancy != nil || bk.CrossCheckLaneActive != nil || bk.ChatActive != nil || bk.SlotUsePct != nil {
			t.Fatalf("values = %+v, want all null", bk)
		}
		wantReason(t, "online_slots_reason", bk.OnlineSlotsReason, "no_capacity_samples")
		wantReason(t, "occupancy_reason", bk.OccupancyReason, "no_use_samples")
		wantReason(t, "slot_use_pct_reason", bk.SlotUsePctReason, "no_use_samples")
		if bk.Excluded.CapacityUnknownSlots != 1 || bk.Excluded.OccupancyUnknownSlots != 1 || bk.Excluded.UnknownCap != 1 || bk.SampledSlots != 1 {
			t.Fatalf("excluded = %+v sampled %d", bk.Excluded, bk.SampledSlots)
		}
	})
	t.Run("capacity but no use: occupancy and percentage are no_use_samples", func(t *testing.T) {
		bk := slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1, SampledSlots: 3, CapacitySlots: 3, CapacityCapSum: 12, Samples: 3, Unattributed: 3}}, 0).Buckets[0]
		wantFloat(t, "online_slots", bk.OnlineSlots, 4)
		if bk.OrdinaryOccupancy != nil || bk.SlotUsePct != nil {
			t.Fatalf("use values = %+v", bk)
		}
		wantReason(t, "occupancy_reason", bk.OccupancyReason, "no_use_samples")
		wantReason(t, "slot_use_pct_reason", bk.SlotUsePctReason, "no_use_samples")
		if bk.OnlineSlotsReason != nil {
			t.Fatalf("online_slots_reason = %v", *bk.OnlineSlotsReason)
		}
	})
}

// A missing bucket is never a measured zero, and the reason precedence is fixed.
func TestMapCapacitySlotsReasonPrecedence(t *testing.T) {
	now := slotsUTC(2026, time.March, 9, 12, 0)
	day := func(n int) (time.Time, time.Time) {
		s := slotsUTC(2026, time.March, n, 0, 0)
		return s, s.AddDate(0, 0, 1)
	}
	d2s, d2e := day(2)
	d8s, d8e := day(8)
	one := func(start, end time.Time, row capacitySlotsRow) apitypes.AnalyticsCapacitySlotsBucketDTO {
		return slotsMap(t, "", slotsBounds(now, []time.Time{start}, []time.Time{end}), []capacitySlotsRow{row}, 0).Buckets[0]
	}
	withHistory := func(h time.Time, row capacitySlotsRow) capacitySlotsRow {
		row.HistoryStart = pgtype.Timestamptz{Time: h, Valid: true}
		return row
	}

	t.Run("no sample at all is no_samples, never zero", func(t *testing.T) {
		bk := one(d8s, d8e, capacitySlotsRow{Idx: 1})
		wantNoValues(t, bk, "no_samples")
		if bk.BucketSlots != 288 || bk.SampledSlots != 0 {
			t.Fatalf("counters = %+v", bk)
		}
	})
	t.Run("a bucket wholly before the first sample", func(t *testing.T) {
		wantNoValues(t, one(d2s, d2e, withHistory(d8s, capacitySlotsRow{Idx: 1})), "before_first_sample")
		// bucket_end equal to history_start is still wholly before it.
		wantNoValues(t, one(d2s, d2e, withHistory(d2e, capacitySlotsRow{Idx: 1})), "before_first_sample")
		// A bucket that ends after history_start but has no sample is a gap.
		wantNoValues(t, one(d2s, d2e, withHistory(d2e.Add(-time.Minute), capacitySlotsRow{Idx: 1})), "no_samples")
	})
	t.Run("before_first_sample needs a history_start", func(t *testing.T) {
		wantNoValues(t, one(d2s, d2e, capacitySlotsRow{Idx: 1}), "no_samples")
	})
	t.Run("zero length", func(t *testing.T) {
		bk := one(d2s, d2s, capacitySlotsRow{Idx: 1, SampledSlots: 3, CapacitySlots: 3, CapacityCapSum: 12, Samples: 3})
		wantNoValues(t, bk, "zero_duration_bucket")
		if bk.BucketSlots != 0 || bk.SampledSlots != 3 || bk.Samples != 3 {
			t.Fatalf("counters must stay observed: %+v", bk)
		}
	})
	t.Run("a bucket starting at or after now has zero duration", func(t *testing.T) {
		b := slotsBounds(now, []time.Time{now}, []time.Time{now.Add(time.Hour)})
		wantNoValues(t, slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1}}, 0).Buckets[0], "zero_duration_bucket")
	})
	t.Run("zero length wins over retention", func(t *testing.T) {
		b := slotsBounds(now, []time.Time{d2s}, []time.Time{d2s})
		wantNoValues(t, slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1}}, 24*time.Hour).Buckets[0], "zero_duration_bucket")
	})
	t.Run("positive duration without a grid point is no_samples", func(t *testing.T) {
		start := slotsUTC(2026, time.March, 2, 0, 1)
		bk := one(start, start.Add(2*time.Minute), capacitySlotsRow{Idx: 1})
		wantNoValues(t, bk, "no_samples")
		if bk.BucketSlots != 0 {
			t.Fatalf("bucket_slots = %d, want 0", bk.BucketSlots)
		}
	})
	t.Run("outside retention nulls every value and keeps the counters", func(t *testing.T) {
		row := capacitySlotsRow{Idx: 1, SampledSlots: 288, CapacitySlots: 288, CapacityCapSum: 1152, UseSlots: 288, UseCapSum: 1152, UseOrdinarySum: 576, Samples: 288, StaleOrOffline: 7}
		got := slotsMap(t, "", slotsBounds(now, []time.Time{d2s}, []time.Time{d2e}), []capacitySlotsRow{row}, 24*time.Hour).Buckets[0]
		wantNoValues(t, got, "outside_retention")
		if got.SampledSlots != 288 || got.Samples != 288 || got.StaleOrOffline != 7 || got.BucketSlots != 288 {
			t.Fatalf("counters = %+v", got)
		}
	})
	t.Run("the retention horizon is inclusive of the bucket end", func(t *testing.T) {
		horizon := 48 * time.Hour
		end := now.Add(-horizon)
		row := capacitySlotsRow{Idx: 1, SampledSlots: 1, CapacitySlots: 1, CapacityCapSum: 4, UseSlots: 1, UseCapSum: 4, Samples: 1}
		at := slotsMap(t, "", slotsBounds(now, []time.Time{end.Add(-time.Hour)}, []time.Time{end}), []capacitySlotsRow{row}, horizon).Buckets[0]
		wantNoValues(t, at, "outside_retention")
		inside := slotsMap(t, "", slotsBounds(now, []time.Time{end.Add(-time.Hour)}, []time.Time{end.Add(time.Second)}), []capacitySlotsRow{row}, horizon).Buckets[0]
		wantFloat(t, "online_slots", inside.OnlineSlots, 4)
	})
	t.Run("retention off applies nothing", func(t *testing.T) {
		row := capacitySlotsRow{Idx: 1, SampledSlots: 1, CapacitySlots: 1, CapacityCapSum: 4, UseSlots: 1, UseCapSum: 4, Samples: 1}
		wantFloat(t, "online_slots", slotsMap(t, "", slotsBounds(now, []time.Time{d2s}, []time.Time{d2e}), []capacitySlotsRow{row}, 0).Buckets[0].OnlineSlots, 4)
	})
	t.Run("retention wins over before_first_sample", func(t *testing.T) {
		row := withHistory(d8s, capacitySlotsRow{Idx: 1})
		wantNoValues(t, slotsMap(t, "", slotsBounds(now, []time.Time{d2s}, []time.Time{d2e}), []capacitySlotsRow{row}, 24*time.Hour).Buckets[0], "outside_retention")
	})
}

func TestMapCapacitySlotsRoundingAndNoClamp(t *testing.T) {
	b, _, _ := slotsOneDay()
	t.Run("six decimals", func(t *testing.T) {
		bk := slotsMap(t, "", b, []capacitySlotsRow{{
			Idx: 1, SampledSlots: 3, CapacitySlots: 3, CapacityCapSum: 10, UseSlots: 3, UseCapSum: 3,
			UseOrdinarySum: 2, UseCrossCheckSum: 1, UseChatSum: 1, Samples: 3,
		}}, 0).Buckets[0]
		wantFloat(t, "online_slots", bk.OnlineSlots, 3.333333)
		wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 0.666667)
		wantFloat(t, "cross_check_lane_active", bk.CrossCheckLaneActive, 0.333333)
		wantFloat(t, "chat_active", bk.ChatActive, 0.333333)
		wantFloat(t, "slot_use_pct", bk.SlotUsePct, 66.666667)
	})
	t.Run("five ordinary on four slots is 125", func(t *testing.T) {
		bk := slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1, SampledSlots: 1, CapacitySlots: 1, CapacityCapSum: 4, UseSlots: 1, UseCapSum: 4, UseOrdinarySum: 5, Samples: 1}}, 0).Buckets[0]
		wantFloat(t, "slot_use_pct", bk.SlotUsePct, 125)
		wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 5)
	})
	t.Run("the three occupancy means stay separate", func(t *testing.T) {
		bk := slotsMap(t, "", b, []capacitySlotsRow{{
			Idx: 1, SampledSlots: 2, CapacitySlots: 2, CapacityCapSum: 8, UseSlots: 2, UseCapSum: 8,
			UseOrdinarySum: 2, UseCrossCheckSum: 6, UseChatSum: 4, Samples: 2,
		}}, 0).Buckets[0]
		wantFloat(t, "ordinary_occupancy", bk.OrdinaryOccupancy, 1)
		wantFloat(t, "cross_check_lane_active", bk.CrossCheckLaneActive, 3)
		wantFloat(t, "chat_active", bk.ChatActive, 2)
		wantFloat(t, "slot_use_pct", bk.SlotUsePct, 25)
	})
}

func TestMapCapacitySlotsRowPlacement(t *testing.T) {
	now := slotsUTC(2026, time.March, 9, 12, 0)
	var starts, ends []time.Time
	for d := 2; d <= 4; d++ {
		s := slotsUTC(2026, time.March, d, 0, 0)
		starts, ends = append(starts, s), append(ends, s.AddDate(0, 0, 1))
	}
	b := slotsBounds(now, starts, ends)
	row := func(idx int32, samples int64) capacitySlotsRow {
		return capacitySlotsRow{Idx: idx, SampledSlots: samples, CapacitySlots: samples, CapacityCapSum: 4 * samples, UseSlots: samples, UseCapSum: 4 * samples, Samples: samples}
	}

	t.Run("rows in any order land at idx-1", func(t *testing.T) {
		got := slotsMap(t, "", b, []capacitySlotsRow{row(3, 30), row(1, 10), row(2, 20)}, 0)
		if len(got.Buckets) != 3 {
			t.Fatalf("buckets = %d", len(got.Buckets))
		}
		for i, bk := range got.Buckets {
			if bk.Index != i || bk.SampledSlots != int64(10*(i+1)) {
				t.Fatalf("bucket %d = index %d sampled %d, want index %d sampled %d", i, bk.Index, bk.SampledSlots, i, 10*(i+1))
			}
		}
	})

	errCases := []struct {
		name string
		b    analytics.Bounds
		rows []capacitySlotsRow
	}{
		{"no rows", b, nil},
		{"idx above the bucket count", b, []capacitySlotsRow{row(1, 1), row(2, 1), row(4, 1)}},
		{"idx zero with buckets", b, []capacitySlotsRow{row(0, 1), row(1, 1), row(2, 1)}},
		{"negative idx", b, []capacitySlotsRow{row(-1, 1), row(1, 1), row(2, 1)}},
		{"duplicate idx", b, []capacitySlotsRow{row(1, 1), row(1, 2), row(2, 1)}},
		{"missing row", b, []capacitySlotsRow{row(1, 1), row(3, 1)}},
		{"extra row", b, []capacitySlotsRow{row(1, 1), row(2, 1), row(3, 1), row(3, 1)}},
		{"empty calendar without rows", slotsBounds(now, nil, nil), nil},
		{"empty calendar with a bucket row", slotsBounds(now, nil, nil), []capacitySlotsRow{row(1, 1)}},
		{"empty calendar with two scope rows", slotsBounds(now, nil, nil), []capacitySlotsRow{row(0, 0), row(0, 0)}},
		{"bucket starts and ends differ in length", slotsBounds(now, starts, ends[:2]), []capacitySlotsRow{row(1, 1), row(2, 1), row(3, 1)}},
	}
	for _, tc := range errCases {
		t.Run("error: "+tc.name, func(t *testing.T) {
			got, err := mapAnalyticsCapacitySlots(capacityReq(t, "", false), tc.b, tc.rows, 0)
			if err == nil || got != nil {
				t.Fatalf("got %+v, %v; want an error and no slots", got, err)
			}
		})
	}
}

func TestMapCapacitySlotsEmptyCalendarKeepsTheScope(t *testing.T) {
	now := slotsUTC(2026, time.March, 9, 12, 0)
	hs := slotsUTC(2026, time.March, 1, 0, 5)
	got := slotsMap(t, "window=all", slotsBounds(now, nil, nil), []capacitySlotsRow{{
		Idx: 0, HistoryStart: pgtype.Timestamptz{Time: hs, Valid: true}, OutsideCalendarSamples: 42,
	}}, 0)
	if got.Buckets == nil || len(got.Buckets) != 0 {
		t.Fatalf("buckets = %#v, want an empty non-nil slice", got.Buckets)
	}
	if !got.OutsideCalendar || got.OutsideCalendarSamples != 42 || got.HistoryStart == nil || *got.HistoryStart != "2026-03-01T00:05:00Z" {
		t.Fatalf("scope = %+v history %v", got, got.HistoryStart)
	}
	raw, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(raw), `"buckets":[]`) {
		t.Fatalf("encoded = %s (%v), want buckets []", raw, err)
	}

	none := slotsMap(t, "", slotsBounds(now, nil, nil), []capacitySlotsRow{{Idx: 0}}, 0)
	if none.OutsideCalendar || none.OutsideCalendarSamples != 0 || none.HistoryStart != nil {
		t.Fatalf("no samples: %+v history %v", none, none.HistoryStart)
	}
}

func TestMapCapacitySlotsWindowFieldsAndScope(t *testing.T) {
	now := slotsUTC(2026, time.March, 9, 12, 0)
	var starts, ends []time.Time
	for d := 2; d <= 3; d++ {
		s := slotsUTC(2026, time.March, d, 0, 0)
		starts, ends = append(starts, s), append(ends, s.AddDate(0, 0, 1))
	}
	rows := []capacitySlotsRow{
		{Idx: 1, SampledSlots: 1, Samples: 3, EphemeralSamples: 2, IsolatedLaneSamples: 1, OutsideCalendarSamples: 7},
		{Idx: 2, SampledSlots: 1, Samples: 3, EphemeralSamples: 5, IsolatedLaneSamples: 4, OutsideCalendarSamples: 7},
	}
	repo := uuid.NewString()
	got := slotsMap(t, "repo="+repo+"&harness=codex&kind=job", slotsBounds(now, starts, ends), rows, 0)
	if got.EphemeralSamples != 7 || got.IsolatedLaneSamples != 5 {
		t.Fatalf("ephemeral %d isolated %d, want the sums 7 and 5", got.EphemeralSamples, got.IsolatedLaneSamples)
	}
	if !got.OutsideCalendar || got.OutsideCalendarSamples != 7 {
		t.Fatalf("outside = %v %d", got.OutsideCalendar, got.OutsideCalendarSamples)
	}
	if want := []string{"repo", "harness", "kind"}; !slices.Equal(got.EffectiveScope.UnattributedSelectors, want) {
		t.Fatalf("selectors = %v, want %v", got.EffectiveScope.UnattributedSelectors, want)
	}
	wantReason(t, "effective_scope.reason", got.EffectiveScope.Reason, "worker_samples_not_attributable")

	req := capacityReq(t, "", false)
	plain, err := mapAnalyticsCapacitySlots(req, slotsBounds(now, starts, ends), rows, 0)
	if err != nil {
		t.Fatal(err)
	}
	if plain.EffectiveScope.UnattributedSelectors == nil || len(plain.EffectiveScope.UnattributedSelectors) != 0 || plain.EffectiveScope.Reason != nil {
		t.Fatalf("plain scope = %+v, want an empty non-nil list and no reason", plain.EffectiveScope)
	}
	if plain.EffectiveScope.User != req.scope().User {
		t.Fatalf("user = %q, want %q", plain.EffectiveScope.User, req.scope().User)
	}
	admin, err := mapAnalyticsCapacitySlots(capacityReq(t, "", true), slotsBounds(now, starts, ends), rows, 0)
	if err != nil || admin.EffectiveScope.User != "all" {
		t.Fatalf("admin all-users scope = %+v (%v)", admin, err)
	}
	for _, only := range []string{"repo=" + repo, "harness=claude", "kind=delivery"} {
		sel := slotsMap(t, only, slotsBounds(now, starts, ends), rows, 0).EffectiveScope.UnattributedSelectors
		if len(sel) != 1 || sel[0] != strings.SplitN(only, "=", 2)[0] {
			t.Fatalf("%s: selectors = %v", only, sel)
		}
	}
}

// slots sits before not_tracked and gauges stays the last member, so the stored document (the DTO
// without its gauges) keeps slots and encodeCapacityWithoutGauges still finds its suffix.
func TestCapacityDTOSlotsPlacementAndOmission(t *testing.T) {
	b, _, _ := slotsOneDay()
	dto := mapAnalyticsCapacity(capacityReq(t, "", false), b, store.AnalyticsCapacityDoc{})
	raw, err := json.Marshal(dto)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"slots"`) {
		t.Fatalf("a DTO without slots must omit the member (not null): %.300s", raw)
	}

	dto.Slots = slotsMap(t, "", b, []capacitySlotsRow{{Idx: 1}}, 0)
	stored, err := encodeCapacityWithoutGauges(dto)
	if err != nil {
		t.Fatalf("encodeCapacityWithoutGauges: %v", err)
	}
	s := string(stored)
	usage, slots, notTracked := strings.Index(s, `"usage_wait"`), strings.Index(s, `"slots"`), strings.Index(s, `"not_tracked"`)
	if usage < 0 || slots < usage || notTracked < slots {
		t.Fatalf("member order usage_wait %d, slots %d, not_tracked %d in %.400s", usage, slots, notTracked, s)
	}
	if strings.Contains(s, `"gauges"`) || !json.Valid(stored) {
		t.Fatalf("stored document keeps gauges or is invalid: %.200s", s)
	}
	full, err := json.Marshal(dto)
	if err != nil || strings.LastIndex(string(full), `"gauges"`) < strings.LastIndex(string(full), `"slots"`) {
		t.Fatalf("gauges must be the last member: %v", err)
	}
}

// handler.New hands the configured retention horizon to the analytics dependencies the live routes
// use, so the live Capacity route marks old buckets outside_retention.
func TestNewCopiesHistoryRetentionIntoAnalyticsDeps(t *testing.T) {
	// A lazily connecting pool: analytics deps read only its size, and nothing here queries.
	pool, err := pgxpool.New(context.Background(), "postgres://unused:unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, retention := range []time.Duration{0, 72 * time.Hour} {
		h := New(pool, nil, config.Config{HistoryRetention: retention}, nil, nil, nil, nil, nil, nil)
		if h.analyticsDeps == nil {
			t.Fatal("handler.New built no analytics deps for a pool")
		}
		if got := h.analyticsDeps.historyRetention; got != retention {
			t.Fatalf("analyticsDeps.historyRetention = %v, want %v", got, retention)
		}
	}
}
