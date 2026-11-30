package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Issue #4892: typed mirror of the jsonb document that AnalyticsOwnerPROutcomes and
// AnalyticsAllPROutcomes return. The SQL is the authority for the shape; DecodeAnalyticsPROutcomesDoc
// rejects unknown keys so a statement change that is not mirrored here fails loudly instead of
// being silently dropped by the handler's DTO mapping.
//
// Conventions: every count is a number of DISTINCT PRs (a first merge happens once per PR, a
// close is counted at most once per PR per bucket). "index" is the zero-based position in the
// bucket_starts / bucket_ends arrays the caller passed; every bucket is present, including
// empty ones. The document carries no coverage verdicts: whether a bucket is complete,
// partial or before tracking is decided by the caller from HistoryStart and the retention
// horizon.

// AnalyticsPROutcomesBucket is one bucket of PR outcomes. Merged counts the PRs whose first merge
// is dated in the bucket and Closed the PRs with at least one close in it; each splits into the
// provider-dated and the observation-dated ones (Merged = MergedProvider + MergedFallback).
// BootstrapMerged and BootstrapClosed count the observation-only bootstrap events dated in the
// bucket (a PR first seen already merged or closed, with no provider time): they are excluded
// from the counts above because their time is when watching started.
type AnalyticsPROutcomesBucket struct {
	Index           int   `json:"index"`
	Merged          int64 `json:"merged"`
	MergedProvider  int64 `json:"merged_provider"`
	MergedFallback  int64 `json:"merged_fallback"`
	Closed          int64 `json:"closed"`
	ClosedProvider  int64 `json:"closed_provider"`
	ClosedFallback  int64 `json:"closed_fallback"`
	BootstrapMerged int64 `json:"bootstrap_merged"`
	BootstrapClosed int64 `json:"bootstrap_closed"`
}

// AnalyticsPROutcomesDoc is the whole PR outcomes document. HistoryStart is the earliest first
// observation (UTC, RFC 3339 with microseconds) over the PRs in scope, nil when none of them has
// a history head. MergeDays is the number of distinct days (the day_starts the caller passed)
// holding at least one counted first merge.
type AnalyticsPROutcomesDoc struct {
	HistoryStart *string                     `json:"history_start"`
	Buckets      []AnalyticsPROutcomesBucket `json:"buckets"`
	MergeDays    int64                       `json:"merge_days"`
}

// DecodeAnalyticsPROutcomesDoc decodes the document strictly: unknown keys and trailing data
// are errors.
func DecodeAnalyticsPROutcomesDoc(doc []byte) (AnalyticsPROutcomesDoc, error) {
	var out AnalyticsPROutcomesDoc
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return AnalyticsPROutcomesDoc{}, fmt.Errorf("decode analytics PR outcomes document: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return AnalyticsPROutcomesDoc{}, errors.New("decode analytics PR outcomes document: trailing data")
	}
	return out, nil
}
