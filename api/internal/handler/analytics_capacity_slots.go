package handler

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893: the sampled worker-slot series of the Capacity response (DTO field slots).
//
// One statement (store.AnalyticsOwnerCapacitySlots, or AnalyticsAllCapacitySlots for an admin
// all-users request) returns one row of counters per route bucket, or one scope-only row with Idx 0
// when the calendar has no bucket. mapAnalyticsCapacitySlots turns those counters into the
// response: the means, the percentage, the bucket_slots grid count and every reason. It is a pure
// function of the request, the calendar, the rows and the retention horizon, so each rule has a
// unit test that needs no database.

const (
	capacityTimeBasisSlots = "sampled_5m"
	// capacitySelectorHarness is the third selector, next to capacitySelectorRepo and
	// capacitySelectorKind, that worker samples cannot be partitioned by.
	capacitySelectorHarness = "harness"

	// capacitySlotGrid is the sampling cadence: every sample sits on a five-minute grid point.
	capacitySlotGrid = 5 * time.Minute
)

// capacitySlotGridOrigin is the grid's anchor: the date_bin origin of the sampler's statement
// (queries/worker_capacity_samples.sql), 2000-01-01T00:00:00Z.
var capacitySlotGridOrigin = time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)

// capacitySlotsRow is one row of either slots statement. The owner and all-users row types have
// identical fields, so the owner row stands for both.
type capacitySlotsRow = store.AnalyticsOwnerCapacitySlotsRow

// capacitySlots reads the sampled slot series inside the snapshot s. plan_cache_mode is forced to
// force_custom_plan for the statement alone: ForceCustomPlans before it and its restore function
// right after, both on the snapshot's own transaction (never in a savepoint, whose release would keep
// the setting), so the gauge statements that follow keep the snapshot's default.
func (d *analyticsDeps) capacitySlots(ctx context.Context, s *store.AnalyticsSnapshot, req analyticsRequest, b analytics.Bounds) (*apitypes.AnalyticsCapacitySlotsDTO, error) {
	// Only window=all can have samples before its calendar start; a day window starts at a bucket
	// whose samples are all read, so nothing lies outside it (-infinity counts none).
	outsideBefore := pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
	if req.window == analytics.WindowAll {
		outsideBefore = analyticsTS(b.From)
	}
	restore, err := s.ForceCustomPlans(ctx)
	if err != nil {
		return nil, err
	}
	if d.beforeSlots != nil {
		if err := d.beforeSlots(ctx, s.DB()); err != nil {
			return nil, err
		}
	}
	var rows []capacitySlotsRow
	if req.allUsers {
		all, err := s.Q.AnalyticsAllCapacitySlots(ctx, store.AnalyticsAllCapacitySlotsParams{
			Now: analyticsTS(b.Now), From: analyticsTS(b.From), OutsideBefore: outsideBefore,
			BucketStarts: analyticsTSList(b.BucketStarts), BucketEnds: analyticsTSList(b.BucketEnds),
		})
		if err != nil {
			return nil, err
		}
		rows = make([]capacitySlotsRow, len(all))
		for i, r := range all {
			rows[i] = capacitySlotsRow(r)
		}
	} else {
		rows, err = s.Q.AnalyticsOwnerCapacitySlots(ctx, store.AnalyticsOwnerCapacitySlotsParams{
			Now: analyticsTS(b.Now), From: analyticsTS(b.From), UserID: req.scopeUser, OutsideBefore: outsideBefore,
			BucketStarts: analyticsTSList(b.BucketStarts), BucketEnds: analyticsTSList(b.BucketEnds),
		})
		if err != nil {
			return nil, err
		}
	}
	if err := restore(ctx); err != nil {
		return nil, err
	}
	return mapAnalyticsCapacitySlots(req, b, rows, d.historyRetention)
}

// capacitySlotsSelectors lists, in the order repo, harness, kind, the selectors the request carried.
// The slice is never nil.
func capacitySlotsSelectors(req analyticsRequest) []string {
	sel := []string{}
	if req.repo != uuid.Nil {
		sel = append(sel, capacitySelectorRepo)
	}
	if req.harness != "" {
		sel = append(sel, capacitySelectorHarness)
	}
	if req.kindName != "" {
		sel = append(sel, capacitySelectorKind)
	}
	return sel
}

// mapAnalyticsCapacitySlots builds the slots series from the statement's rows. Rows may arrive in
// any order: row Idx (1-based) lands at bucket Idx-1. A result that is not one row per bucket (a
// missing, duplicate or out-of-range index, no rows at all, or for an empty calendar anything but one
// scope-only row with Idx 0) is an error and never an invented zero bucket. retention is the
// retention horizon (0 = off).
func mapAnalyticsCapacitySlots(req analyticsRequest, b analytics.Bounds, rows []capacitySlotsRow, retention time.Duration) (*apitypes.AnalyticsCapacitySlotsDTO, error) {
	n := len(b.BucketStarts)
	if len(b.BucketEnds) != n {
		return nil, fmt.Errorf("analytics capacity slots: %d bucket starts but %d bucket ends", n, len(b.BucketEnds))
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("analytics capacity slots: the statement returned no rows for %d buckets", n)
	}
	if n == 0 && (len(rows) != 1 || rows[0].Idx != 0) {
		return nil, fmt.Errorf("analytics capacity slots: an empty calendar must give one scope row with idx 0, got %d rows (first idx %d)", len(rows), rows[0].Idx)
	}
	byBucket := make([]*capacitySlotsRow, n)
	if n > 0 {
		for i := range rows {
			idx := int(rows[i].Idx)
			if idx < 1 || idx > n {
				return nil, fmt.Errorf("analytics capacity slots: row idx %d is outside 1..%d", rows[i].Idx, n)
			}
			if byBucket[idx-1] != nil {
				return nil, fmt.Errorf("analytics capacity slots: duplicate row for idx %d", idx)
			}
			byBucket[idx-1] = &rows[i]
		}
		for i, r := range byBucket {
			if r == nil {
				return nil, fmt.Errorf("analytics capacity slots: no row for idx %d of %d", i+1, n)
			}
		}
	}

	scope := rows[0] // the scope columns are identical on every row
	out := &apitypes.AnalyticsCapacitySlotsDTO{
		TimeBasis: capacityTimeBasisSlots,
		EffectiveScope: apitypes.AnalyticsCapacitySlotsEffectiveScopeDTO{
			User:                  req.scope().User,
			UnattributedSelectors: capacitySlotsSelectors(req),
		},
		OutsideCalendar:        scope.OutsideCalendarSamples > 0,
		OutsideCalendarSamples: scope.OutsideCalendarSamples,
		Buckets:                make([]apitypes.AnalyticsCapacitySlotsBucketDTO, 0, n),
	}
	if len(out.EffectiveScope.UnattributedSelectors) > 0 {
		reason := store.AnalyticsReasonWorkerSamplesNotAttributable
		out.EffectiveScope.Reason = &reason
	}
	var historyStart *time.Time
	if scope.HistoryStart.Valid && scope.HistoryStart.InfinityModifier == pgtype.Finite {
		hs := scope.HistoryStart.Time.UTC()
		historyStart = &hs
		formatted := hs.Format(time.RFC3339Nano)
		out.HistoryStart = &formatted
	}
	for i, r := range byBucket {
		bucket := capacitySlotsBucket(b, i, *r, historyStart, retention)
		out.EphemeralSamples += r.EphemeralSamples
		out.IsolatedLaneSamples += r.IsolatedLaneSamples
		out.Buckets = append(out.Buckets, bucket)
	}
	return out, nil
}

// capacitySlotsBucket maps the counters of route bucket i, applying the reasons in precedence order:
// zero_duration_bucket, outside_retention, then before_first_sample or no_samples for a bucket with
// no sampled slot, and otherwise the per-measure reasons. Counters are the observed values whatever
// the reason.
func capacitySlotsBucket(b analytics.Bounds, i int, r capacitySlotsRow, historyStart *time.Time, retention time.Duration) apitypes.AnalyticsCapacitySlotsBucketDTO {
	start, end := b.BucketStarts[i], b.BucketEnds[i]
	slots := capacityGridPoints(start, end, b.Now)
	out := apitypes.AnalyticsCapacitySlotsBucketDTO{
		Index:          i,
		BucketSlots:    slots,
		SampledSlots:   r.SampledSlots,
		Samples:        r.Samples,
		StaleOrOffline: r.StaleOrOffline,
		Excluded: apitypes.AnalyticsCapacitySlotsExcludedDTO{
			Unattributed:          r.Unattributed,
			UnknownCap:            r.UnknownCap,
			CapacityUnknownSlots:  r.SampledSlots - r.CapacitySlots,
			OccupancyUnknownSlots: r.SampledSlots - r.UseSlots,
		},
	}
	allNull := func(reason string) apitypes.AnalyticsCapacitySlotsBucketDTO {
		out.OnlineSlotsReason, out.OccupancyReason, out.SlotUsePctReason = &reason, &reason, &reason
		return out
	}
	limit := end
	if b.Now.Before(limit) {
		limit = b.Now
	}
	switch {
	case !limit.After(start):
		// Zero duration: min(end, now) <= start leaves no instant in the bucket.
		return allNull(store.AnalyticsReasonZeroDurationBucket)
	case retention > 0 && !end.After(b.Now.Add(-retention)):
		return allNull(store.AnalyticsReasonOutsideRetention)
	case r.SampledSlots == 0:
		if historyStart != nil && !end.After(*historyStart) {
			return allNull(store.AnalyticsReasonBeforeFirstSample)
		}
		return allNull(store.AnalyticsReasonNoSamples)
	}

	if r.CapacitySlots == 0 {
		reason := store.AnalyticsReasonNoCapacitySamples
		out.OnlineSlotsReason = &reason
	} else {
		out.OnlineSlots = capacityRound(float64(r.CapacityCapSum) / float64(r.CapacitySlots))
	}
	if r.UseSlots == 0 {
		reason := store.AnalyticsReasonNoUseSamples
		out.OccupancyReason, out.SlotUsePctReason = &reason, &reason
		return out
	}
	use := float64(r.UseSlots)
	out.OrdinaryOccupancy = capacityRound(float64(r.UseOrdinarySum) / use)
	out.CrossCheckLaneActive = capacityRound(float64(r.UseCrossCheckSum) / use)
	out.ChatActive = capacityRound(float64(r.UseChatSum) / use)
	if r.UseCapSum == 0 {
		reason := store.AnalyticsReasonZeroDenominator
		out.SlotUsePctReason = &reason
	} else {
		out.SlotUsePct = capacityRound(100 * float64(r.UseOrdinarySum) / float64(r.UseCapSum))
	}
	return out
}

// capacityRound rounds to six decimals, the precision of every rate in the analytics documents.
func capacityRound(x float64) *float64 {
	v := math.Round(x*1e6) / 1e6
	return &v
}

// capacityGridPoints counts the grid points g (five-minute multiples from capacitySlotGridOrigin) with
// start <= g < min(end, now): the sampler's points the statement assigns to the bucket. Zero when
// min(end, now) <= start, and also when a positive-duration range holds no grid point. now is
// truncated to the microsecond, the precision the statement compares at.
func capacityGridPoints(start, end, now time.Time) int64 {
	limit := end
	if now.Before(limit) {
		limit = now
	}
	limit = limit.Truncate(time.Microsecond)
	if !limit.After(start) {
		return 0
	}
	// Grid points below x: ceil((x - origin) / grid). The difference of two such counts is the
	// number of points in [start, limit).
	return capacityGridPointsBelow(limit) - capacityGridPointsBelow(start)
}

// capacityGridPointsBelow is the number of grid points strictly before x, counted from the
// origin (negative before it): the ceiling of the offset in grid units.
func capacityGridPointsBelow(x time.Time) int64 {
	off := x.Sub(capacitySlotGridOrigin)
	k := int64(off / capacitySlotGrid)
	if off%capacitySlotGrid > 0 {
		k++
	}
	return k
}
