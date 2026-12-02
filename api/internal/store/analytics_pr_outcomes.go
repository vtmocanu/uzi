package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// Issue #4892: typed mirror of the jsonb document that AnalyticsOwnerPROutcomes and
// AnalyticsAllPROutcomes return. The SQL is the authority for the shape; DecodeAnalyticsPROutcomesDoc
// rejects unknown keys so a statement change that is not mirrored here fails loudly instead of
// being silently dropped by the handler's DTO mapping.
//
// Conventions: the merged, closed and run_end counts are numbers of DISTINCT PRs (a first merge
// happens once per PR, a close is counted at most once per PR per bucket). The bootstrap fields
// count events, which are one per PR in practice (a bootstrap is the first event a watcher
// records for a PR). "index" is the zero-based position in the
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
//
// RunEnd is the run end to merge of the counted first merges in the window when the statement ran
// with with_run_end true (Quality and Flow); with it false (Spend) every RunEnd member is zero or nil.
type AnalyticsPROutcomesDoc struct {
	HistoryStart *string                     `json:"history_start"`
	Buckets      []AnalyticsPROutcomesBucket `json:"buckets"`
	MergeDays    int64                       `json:"merge_days"`
	RunEnd       AnalyticsPROutcomesRunEnd   `json:"run_end"`
}

// AnalyticsPROutcomesRunEnd is the run end to merge measure over the counted first merges in the
// window. A merge is measured when the scope has a delivery run on its PR that finished at or
// before the merge's event time; the run end is the latest such finish. With with_run_end true,
// Measured + NoRunEnd is the number of counted first merges (with it false both are 0). P50 and P90 are the seconds from run end to merge, each
// its own percentile over the measured merges, nil exactly when Measured is 0. Provider and
// ObservationFallback split the measured merges by the merge's time source
// (Measured = Provider + ObservationFallback).
type AnalyticsPROutcomesRunEnd struct {
	Measured            int64    `json:"measured"`
	NoRunEnd            int64    `json:"no_run_end"`
	P50                 *float64 `json:"p50"`
	P90                 *float64 `json:"p90"`
	Provider            int64    `json:"provider"`
	ObservationFallback int64    `json:"observation_fallback"`
}

// DecodeAnalyticsPROutcomesDoc decodes the document strictly: unknown keys, trailing data, a
// null document and a missing or null required member are errors, so a statement that stops
// emitting a count can never reach the API as a recorded zero. Only history_start, p50 and p90
// may be null (they must still be present).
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
	if err := requirePROutcomesMembers(doc); err != nil {
		return AnalyticsPROutcomesDoc{}, fmt.Errorf("decode analytics PR outcomes document: %w", err)
	}
	return out, nil
}

// requirePROutcomesMembers checks that every member of the document, its buckets and its
// run_end is present, and that every member other than the nullable ones is not null.
func requirePROutcomesMembers(doc []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil {
		return err
	}
	if top == nil {
		return errors.New("null document")
	}
	if err := requireMembersOf("document", top, reflect.TypeFor[AnalyticsPROutcomesDoc]()); err != nil {
		return err
	}
	var buckets []map[string]json.RawMessage
	if err := json.Unmarshal(top["buckets"], &buckets); err != nil {
		return err
	}
	for i, b := range buckets {
		if err := requireMembersOf(fmt.Sprintf("bucket %d", i), b, reflect.TypeFor[AnalyticsPROutcomesBucket]()); err != nil {
			return err
		}
	}
	var runEnd map[string]json.RawMessage
	if err := json.Unmarshal(top["run_end"], &runEnd); err != nil {
		return err
	}
	return requireMembersOf("run_end", runEnd, reflect.TypeFor[AnalyticsPROutcomesRunEnd]())
}

// requireMembersOf requires every JSON member of the struct type: a pointer field may be null,
// every other field must be present and not null. The lists come from the struct tags, so a new
// field is required as soon as it is added.
func requireMembersOf(where string, m map[string]json.RawMessage, t reflect.Type) error {
	var nonNull, nullable []string
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		if f.Type.Kind() == reflect.Pointer {
			nullable = append(nullable, name)
		} else {
			nonNull = append(nonNull, name)
		}
	}
	return requireMembers(where, m, nonNull, nullable)
}

func requireMembers(where string, m map[string]json.RawMessage, nonNull, nullable []string) error {
	if m == nil {
		return fmt.Errorf("%s is null", where)
	}
	for _, k := range nonNull {
		v, ok := m[k]
		if !ok {
			return fmt.Errorf("%s: missing %q", where, k)
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("%s: %q is null", where, k)
		}
	}
	for _, k := range nullable {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("%s: missing %q", where, k)
		}
	}
	return nil
}
