package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: the PR merge and close history of Spend and Quality (PRD 4892). One store
// statement per scope (AnalyticsOwnerPROutcomes, AnalyticsAllPROutcomes) returns the counts per
// bucket; this file runs it inside the route's snapshot and decides, per bucket and per series,
// what the counts can honestly claim: which buckets are complete, partial, before tracking or
// trimmed by retention, and which are not recorded at all. The statement carries no coverage
// verdict, so a missing history is never shown as zero.

// Coverage values of one series of one bucket.
const (
	prCoverageComplete         = "complete"
	prCoveragePartial          = "partial"
	prCoveragePreTracking      = "pre_tracking"
	prCoverageRetentionTrimmed = "retention_trimmed"
	prCoverageNotRecorded      = "not_recorded"
)

// Reasons of a null series value. Each equals the coverage value that explains it.
const (
	prReasonNotRecorded      = "not_recorded"
	prReasonRetentionTrimmed = "retention_trimmed"
)

// prLimitationObservationFallback is added to the limitations when any counted merge or close
// takes its time from the observation instead of the forge.
const prLimitationObservationFallback = "observation_time_fallback"

// prOutcomesLimitations are the limitation codes emitted on every response that carries
// pr_outcomes, in this order (docs/pr-history.md "Coverage limits"; retention_policy_history_unknown
// is the retention caveat: an earlier policy may already have deleted events inside today's horizon).
var prOutcomesLimitations = []string{
	"reverted_transitions_unseen",
	"pre_tracking_terminal_states",
	"connection_owner_observations_only",
	"unwatched_prs_not_recorded",
	"close_edge_gap",
	"skewed_observations_dropped",
	"retention_policy_history_unknown",
}

// prOutcomesResult is the PR outcomes of one request: the DTO plus the counts the Quality
// merge-day activity needs. dto is never mutated after it is built, because the stored build
// shares one result across the Spend variants (analyticsDeps.prOutcomesMemo).
type prOutcomesResult struct {
	dto *apitypes.AnalyticsPROutcomesDTO
	// merges is the number of counted first merges in the window and mergeDays the number of
	// local days holding at least one of them.
	merges, mergeDays int64
}

// analyticsPROutcomesStatement is the one PR outcomes statement a request runs: owner-shaped
// (always filtered to one user, including an admin's selected user) or all-scope.
type analyticsPROutcomesStatement struct {
	owner *store.AnalyticsOwnerPROutcomesParams
	all   *store.AnalyticsAllPROutcomesParams
}

// buildPROutcomesStatement picks the statement and fills its parameters. Like the other
// analytics statements it branches on req.allUsers only, never on the route that was mounted: an
// admin request with user=<uuid> reads exactly what that user's owner route reads.
func buildPROutcomesStatement(req analyticsRequest, b analytics.Bounds, dayStarts []time.Time) analyticsPROutcomesStatement {
	var repo pgtype.UUID
	if req.repo != uuid.Nil {
		repo = pgtype.UUID{Bytes: req.repo, Valid: true}
	}
	var harness pgtype.Text
	if req.harness != "" {
		harness = pgtype.Text{String: req.harness, Valid: true}
	}
	days := analyticsTSList(dayStarts)
	starts, ends := analyticsTSList(b.BucketStarts), analyticsTSList(b.BucketEnds)
	if req.allUsers {
		return analyticsPROutcomesStatement{all: &store.AnalyticsAllPROutcomesParams{
			DayStarts: days, BucketStarts: starts, BucketEnds: ends,
			RepoID: repo, Harness: harness, Kinds: req.kinds, DeliveryKinds: runkind.Delivery(),
			From: analyticsTS(b.From),
		}}
	}
	return analyticsPROutcomesStatement{owner: &store.AnalyticsOwnerPROutcomesParams{
		DayStarts: days, BucketStarts: starts, BucketEnds: ends,
		UserID: req.scopeUser,
		RepoID: repo, Harness: harness, Kinds: req.kinds, DeliveryKinds: runkind.Delivery(),
		From: analyticsTS(b.From),
	}}
}

// retentionHorizon is the close retention horizon at now: retention before now, to the
// microsecond like the sweep's cutoff (store.HistoryRetentionSession.Cutoff). Nil when retention
// is off.
func retentionHorizon(now time.Time, retention time.Duration) *time.Time {
	if retention <= 0 {
		return nil
	}
	h := now.Add(-time.Duration(retention.Microseconds()) * time.Microsecond)
	return &h
}

// prOutcomes runs the PR outcomes statement of the request inside the snapshot and builds the
// result. now is the live request instant or the stored build instant; the retention horizon is
// derived from it.
func (d *analyticsDeps) prOutcomes(ctx context.Context, s *store.AnalyticsSnapshot, req analyticsRequest, b analytics.Bounds, loc *time.Location, now time.Time) (prOutcomesResult, error) {
	dayStarts, err := analytics.LocalDayStarts(b, loc)
	if err != nil {
		return prOutcomesResult{}, fmt.Errorf("local day starts: %w", err)
	}
	stmt := buildPROutcomesStatement(req, b, dayStarts)
	horizon := retentionHorizon(now, d.historyRetention)

	key := ""
	if d.prOutcomesMemo != nil {
		// The key is the whole reader input: the statement parameters and the horizon.
		kb, merr := json.Marshal(struct {
			Owner   *store.AnalyticsOwnerPROutcomesParams
			All     *store.AnalyticsAllPROutcomesParams
			Horizon *time.Time
		}{stmt.owner, stmt.all, horizon})
		if merr == nil {
			key = string(kb)
			if hit, ok := d.prOutcomesMemo[key]; ok {
				return hit, nil
			}
		}
	}

	var raw []byte
	if stmt.owner != nil {
		raw, err = s.Q.AnalyticsOwnerPROutcomes(ctx, *stmt.owner)
	} else {
		raw, err = s.Q.AnalyticsAllPROutcomes(ctx, *stmt.all)
	}
	if err != nil {
		return prOutcomesResult{}, err
	}
	doc, err := store.DecodeAnalyticsPROutcomesDoc(raw)
	if err != nil {
		return prOutcomesResult{}, err
	}
	res, err := buildPROutcomes(doc, b, horizon)
	if err != nil {
		return prOutcomesResult{}, err
	}
	if key != "" {
		d.prOutcomesMemo[key] = res
	}
	return res, nil
}

// buildPROutcomes turns the store document into the DTO. The coverage of a series of the bucket
// [s, e), with X the history start and H the retention horizon:
//   - X nil: every value is null, reason and coverage not_recorded;
//   - merged: e <= X pre_tracking; s <= X < e partial; else complete. A first merge is never
//     deleted by retention, so merged is never retention_trimmed;
//   - closed: e <= H retention_trimmed (value null); else e <= X pre_tracking; else s <= X < e or
//     s <= H < e partial; else complete.
//
// A document with merges but no merge day is a contradiction and an error, never a wrong value.
func buildPROutcomes(doc store.AnalyticsPROutcomesDoc, b analytics.Bounds, horizon *time.Time) (prOutcomesResult, error) {
	if len(b.BucketStarts) != len(b.BucketEnds) || len(doc.Buckets) != len(b.BucketStarts) {
		return prOutcomesResult{}, fmt.Errorf("analytics: PR outcomes document has %d buckets for %d calendar buckets", len(doc.Buckets), len(b.BucketStarts))
	}
	var x *time.Time
	if doc.HistoryStart != nil {
		t, err := time.Parse(time.RFC3339Nano, *doc.HistoryStart)
		if err != nil {
			return prOutcomesResult{}, fmt.Errorf("analytics: unparsable PR history start %q: %w", *doc.HistoryStart, err)
		}
		t = t.UTC()
		x = &t
	}

	out := &apitypes.AnalyticsPROutcomesDTO{
		Buckets:     make([]apitypes.AnalyticsPROutcomeBucketDTO, 0, len(doc.Buckets)),
		Limitations: append([]string(nil), prOutcomesLimitations...),
	}
	if x != nil {
		hs := *x
		out.HistoryStart = &hs
		cs := hs
		if horizon != nil && horizon.After(cs) {
			cs = horizon.UTC()
		}
		out.ClosedStart = &cs
	}

	var merges int64
	for i, bk := range doc.Buckets {
		if bk.Index != i {
			return prOutcomesResult{}, fmt.Errorf("analytics: PR outcomes bucket %d carries index %d", i, bk.Index)
		}
		cell := apitypes.AnalyticsPROutcomeBucketDTO{Index: i}
		if x == nil {
			cell.Merged = prNullCount(prReasonNotRecorded, prCoverageNotRecorded)
			cell.Closed = prNullCount(prReasonNotRecorded, prCoverageNotRecorded)
			out.Buckets = append(out.Buckets, cell)
			continue
		}
		s, e := b.BucketStarts[i], b.BucketEnds[i]

		cell.Merged = prCount(bk.Merged, mergedCoverage(s, e, *x))
		merges += bk.Merged
		out.MergedTimeSources.Provider += bk.MergedProvider
		out.MergedTimeSources.ObservationFallback += bk.MergedFallback
		out.BootstrapWithoutTime.Merged += bk.BootstrapMerged

		if cov := closedCoverage(s, e, *x, horizon); cov == prCoverageRetentionTrimmed {
			cell.Closed = prNullCount(prReasonRetentionTrimmed, prCoverageRetentionTrimmed)
		} else {
			cell.Closed = prCount(bk.Closed, cov)
			out.ClosedTimeSources.Provider += bk.ClosedProvider
			out.ClosedTimeSources.ObservationFallback += bk.ClosedFallback
			out.BootstrapWithoutTime.Closed += bk.BootstrapClosed
		}
		out.Buckets = append(out.Buckets, cell)
	}

	if merges > 0 && doc.MergeDays <= 0 {
		return prOutcomesResult{}, errors.New("analytics: PR outcomes document counts merges but no merge day")
	}
	if out.MergedTimeSources.ObservationFallback > 0 || out.ClosedTimeSources.ObservationFallback > 0 {
		out.Limitations = append(out.Limitations, prLimitationObservationFallback)
	}
	return prOutcomesResult{dto: out, merges: merges, mergeDays: doc.MergeDays}, nil
}

// mergedCoverage is the coverage of the merged series of the bucket [s, e) given the history
// start x.
func mergedCoverage(s, e, x time.Time) string {
	switch {
	case !e.After(x):
		return prCoveragePreTracking
	case !s.After(x):
		return prCoveragePartial
	}
	return prCoverageComplete
}

// closedCoverage is the coverage of the closed series of the bucket [s, e) given the history
// start x and the retention horizon h (nil when retention is off). Precedence: retention_trimmed,
// then pre_tracking, then partial, then complete.
func closedCoverage(s, e, x time.Time, h *time.Time) string {
	if h != nil && !e.After(*h) {
		return prCoverageRetentionTrimmed
	}
	if !e.After(x) {
		return prCoveragePreTracking
	}
	if (!s.After(x) && x.Before(e)) || (h != nil && !s.After(*h) && h.Before(e)) {
		return prCoveragePartial
	}
	return prCoverageComplete
}

func prCount(v int64, coverage string) apitypes.AnalyticsPROutcomeCountDTO {
	return apitypes.AnalyticsPROutcomeCountDTO{Value: &v, Coverage: coverage}
}

func prNullCount(reason, coverage string) apitypes.AnalyticsPROutcomeCountDTO {
	return apitypes.AnalyticsPROutcomeCountDTO{Reason: &reason, Coverage: coverage}
}
