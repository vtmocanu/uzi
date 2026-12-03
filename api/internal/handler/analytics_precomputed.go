package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/analyticsprecompute"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issues #4771 and #4837: the admin all-users all-time responses (Spend, Reliability, Capacity,
// Quality and Flow), built in the background and served from stored documents. This file holds the
// section registry, the serving path and the builders; the scheduler that calls them lives in
// package analyticsprecompute.

// AllTimeSpendSection is the section name under which the all-time Spend documents are stored.
const AllTimeSpendSection = "spend"

// allTimeDefaultKey is the one variant key of a section with a single stored document.
const allTimeDefaultKey = "default"

// analyticsPrecomputedReadTimeout bounds the one-row read of a stored document.
const analyticsPrecomputedReadTimeout = 2 * time.Second

// allTimeSpendKey is the variant key of one stored Spend document.
func allTimeSpendKey(split, breakdown string) string {
	return "split=" + split + "&breakdown=" + breakdown
}

// allTimeReliabilityKey is the variant key of one stored Reliability document.
func allTimeReliabilityKey(breakdown string) string {
	return "breakdown=" + breakdown
}

// allTimeVariant is one stored document of a section: its key and the query the live request of
// that variant carries.
type allTimeVariant struct {
	key   string
	query url.Values
}

// allTimeVariants lists the variants of one section's generation in storage order. They derive from
// the request's own choice lists, so a dimension added there is built here without a second edit.
func allTimeVariants(section string) []allTimeVariant {
	r := analyticsRequest{allUsers: true}
	var out []allTimeVariant
	switch section {
	case analytics.SectionSpend:
		for _, split := range r.splitChoices() {
			for _, breakdown := range r.breakdownChoices() {
				out = append(out, allTimeVariant{allTimeSpendKey(split, breakdown), url.Values{"window": {"all"}, "split": {split}, "breakdown": {breakdown}}})
			}
		}
	case analytics.SectionReliability:
		for _, breakdown := range r.breakdownChoices() {
			out = append(out, allTimeVariant{allTimeReliabilityKey(breakdown), url.Values{"window": {"all"}, "breakdown": {breakdown}}})
		}
	default:
		out = append(out, allTimeVariant{allTimeDefaultKey, url.Values{"window": {"all"}}})
	}
	return out
}

func allTimeKeys(section string) []string {
	vs := allTimeVariants(section)
	keys := make([]string, 0, len(vs))
	for _, v := range vs {
		keys = append(keys, v.key)
	}
	return keys
}

// AllTimeSpendKeys lists the variant keys of one Spend generation: every split against every
// breakdown an admin all-users request may name, split-major.
func AllTimeSpendKeys() []string { return allTimeKeys(analytics.SectionSpend) }

// storedKey is the variant key of the stored document a precomputed request reads.
func storedKey(req analyticsRequest) string {
	switch req.section {
	case analytics.SectionSpend:
		return allTimeSpendKey(req.split, req.breakdown)
	case analytics.SectionReliability:
		return allTimeReliabilityKey(req.breakdown)
	}
	return allTimeDefaultKey
}

// AllTimeSections is the registry of stored all-time sections in build order: spend, reliability,
// capacity, quality, flow. The section names are the analytics.Section* constants.
// historyRetention is the configured UZI_HISTORY_RETENTION horizon (0 = off). The stored Spend,
// Quality and Flow documents use it for PR close coverage at the build instant. The stored
// Capacity document marks slots buckets wholly older than it as outside_retention.
func AllTimeSections(historyRetention time.Duration) []analyticsprecompute.Section {
	names := []string{analytics.SectionSpend, analytics.SectionReliability, analytics.SectionCapacity, analytics.SectionQuality, analytics.SectionFlow}
	out := make([]analyticsprecompute.Section, 0, len(names))
	for _, name := range names {
		out = append(out, analyticsprecompute.Section{
			Name: name,
			Keys: allTimeKeys(name),
			Build: func(ctx context.Context, s *store.AnalyticsSnapshot, now time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
				return buildAllTimeDocs(ctx, s, now, name, historyRetention)
			},
		})
	}
	return out
}

// analyticsSnapshotStale reports whether a document generated at generatedAt is older than twice
// the build interval at now (exactly twice is not stale).
func analyticsSnapshotStale(now, generatedAt time.Time, interval time.Duration) bool {
	return now.After(generatedAt.Add(interval).Add(interval))
}

// isNonEmptyJSONObject reports whether b starts with '{', ends with '}' and has something other
// than whitespace between them, so a member can be appended after a comma, and is valid JSON.
func isNonEmptyJSONObject(b []byte) bool {
	if len(b) < 3 || b[0] != '{' || b[len(b)-1] != '}' {
		return false
	}
	return len(bytes.TrimSpace(b[1:len(b)-1])) > 0 && json.Valid(b)
}

func (h *Handler) readStoredDoc(ctx context.Context, section, key string) ([]byte, time.Time, error) {
	if h.analyticsPrecomputedDoc != nil {
		return h.analyticsPrecomputedDoc(ctx, section, key)
	}
	row, err := h.q.GetAnalyticsPrecomputedDoc(ctx, store.GetAnalyticsPrecomputedDocParams{Section: section, VariantKey: key})
	if err != nil {
		return nil, time.Time{}, err
	}
	return row.Document, row.GeneratedAt.Time, nil
}

// loadStored reads and validates the stored document of (section, key). When ok is false the
// response (pending 503, error mapping, or the sanitized 500) is already written.
func (h *Handler) loadStored(w http.ResponseWriter, r *http.Request, section, key string) (doc []byte, generatedAt time.Time, ok bool) {
	ctx, cancel := context.WithTimeout(r.Context(), analyticsPrecomputedReadTimeout)
	defer cancel()
	raw, generatedAt, err := h.readStoredDoc(ctx, section, key)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		w.Header().Set("Retry-After", "60")
		httpx.Error(w, http.StatusServiceUnavailable, "analytics snapshot pending, retry later")
		return nil, time.Time{}, false
	case err != nil:
		analyticsFail(w, r, err)
		return nil, time.Time{}, false
	}
	trimmed := bytes.TrimSpace(raw)
	if !isNonEmptyJSONObject(trimmed) {
		slog.Error("analytics: stored document is not a non-empty JSON object", "section", section, "len", len(raw))
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return nil, time.Time{}, false
	}
	return trimmed, generatedAt, true
}

// writeStored writes the stored document with, when gauges is non-nil, the live gauges member and
// then the snapshot member appended. doc is a non-empty JSON object.
func (h *Handler) writeStored(w http.ResponseWriter, doc []byte, generatedAt time.Time, gauges []byte, now time.Time) {
	stale := analyticsSnapshotStale(now.UTC(), generatedAt, h.cfg.AnalyticsSnapshotInterval)
	meta, err := json.Marshal(apitypes.AnalyticsSnapshotMetaDTO{GeneratedAt: generatedAt.UTC(), Stale: stale})
	if err != nil {
		slog.Error("analytics: encode snapshot member", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	var body []byte
	body = append(body, doc[:len(doc)-1]...)
	if gauges != nil {
		body = append(body, `,"gauges":`...)
		body = append(body, gauges...)
	}
	body = append(body, `,"snapshot":`...)
	body = append(body, meta...)
	body = append(body, "}\n"...)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body) //nolint:gosec // G705: application/json built from a json.Valid stored object plus server-encoded members, with nosniff set above; not HTML
}

// serveStored answers an admin all-users all-time request from the stored document of its
// variant. Spend, Reliability, Quality and Flow read one row and take no analytics admission slot;
// Capacity adds live gauges (serveStoredCapacity).
func (h *Handler) serveStored(w http.ResponseWriter, r *http.Request, userID uuid.UUID, req analyticsRequest, now time.Time) {
	w.Header().Set("Cache-Control", "private, no-store")
	doc, generatedAt, ok := h.loadStored(w, r, req.section, storedKey(req))
	if !ok {
		return
	}
	if req.section == analytics.SectionCapacity {
		h.serveStoredCapacity(w, r, userID, req, doc, generatedAt, now)
		return
	}
	h.writeStored(w, doc, generatedAt, nil, now)
}

// serveStoredCapacity completes a stored Capacity document with the live provider gauges. The
// stored document is read first, so a pending snapshot never touches admission; the slot is then held
// through the write. now is the request clock captured by serveAnalytics before parsing, as on the
// live route. It skips authorize: the stored request is fixed (all users, unfiltered, UTC).
func (h *Handler) serveStoredCapacity(w http.ResponseWriter, r *http.Request, userID uuid.UUID, req analyticsRequest, doc []byte, generatedAt time.Time, now time.Time) {
	deps := h.analyticsDeps
	release, err := deps.admission.Acquire(userID.String(), analytics.SectionCapacity)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		httpx.Error(w, http.StatusServiceUnavailable, "analytics busy, retry shortly")
		return
	}
	defer release()

	var gauges apitypes.AnalyticsCapacityGaugesDTO
	var codex capacityCodexSet
	err = store.RunAnalyticsSnapshot(r.Context(), deps.begin, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		var ferr error
		if gauges.Anthropic, ferr = h.anthropicGauge(ctx, deps, s, req, now); ferr != nil {
			return ferr
		}
		codex, ferr = h.readCodexGauge(ctx, deps, s, req)
		return ferr
	})
	if err != nil {
		analyticsFail(w, r, err)
		return
	}
	var ok bool
	if gauges.Codex, ok = h.observeCapacityCodex(r, deps, req, codex, now); !ok {
		return
	}
	enc, err := json.Marshal(gauges)
	if err != nil {
		slog.Error("analytics: encode capacity gauges", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.writeStored(w, doc, generatedAt, enc, now)
}

// Test-only hooks of BuildAllTimeSpendDocs (nil in production). The index is 1-based: variant i of
// len(AllTimeSpendKeys()). beforeVariant runs before the variant is built, afterVariant after it
// was built and encoded; a returned error fails the whole build. They apply to the Spend section only.
var (
	allTimeSpendBeforeVariant func(i int, key string) error
	allTimeSpendAfterVariant  func(i int, key string) error
)

// BuildAllTimeSpendDocs builds every variant of the admin all-users all-time Spend response from
// one snapshot s at the instant now, in AllTimeSpendKeys order. Any failure returns an error and no
// documents, so a partial generation is never handed to a publisher. now is the build's single
// reference instant (UTC, microsecond precision). It builds with history retention off, so the
// PR outcomes carry no retention horizon; production builds go through AllTimeSections, which
// carries the configured retention. It is a test-only Build value.
func BuildAllTimeSpendDocs(ctx context.Context, s *store.AnalyticsSnapshot, now time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
	return buildAllTimeDocs(ctx, s, now, analytics.SectionSpend, 0)
}

// buildAllTimeDocs builds every variant of one section from the snapshot s at now, running the live
// builder of each variant's parsed request. Any failure returns an error and no documents.
// historyRetention is the configured history retention (0 when off). The call shares one PR
// outcomes reader run across the variants whose reader parameters are equal (the Spend variants
// differ only in split and breakdown, which the reader does not take).
func buildAllTimeDocs(ctx context.Context, s *store.AnalyticsSnapshot, now time.Time, section string, historyRetention time.Duration) ([]store.AnalyticsPrecomputedDoc, error) {
	now = now.UTC().Truncate(time.Microsecond)
	deps := &analyticsDeps{tzLoader: time.LoadLocation, historyRetention: historyRetention, prOutcomesMemo: map[string]prOutcomesResult{}}
	variants := allTimeVariants(section)
	docs := make([]store.AnalyticsPrecomputedDoc, 0, len(variants))
	for i, v := range variants {
		hooked := section == analytics.SectionSpend
		if hook := allTimeSpendBeforeVariant; hooked && hook != nil {
			if err := hook(i+1, v.key); err != nil {
				return nil, fmt.Errorf("all-time %s %s: %w", section, v.key, err)
			}
		}
		req, msg := parseAnalyticsRequest(v.query, true, section, uuid.Nil, true)
		if msg != "" || !req.precomputed {
			return nil, fmt.Errorf("all-time %s %s: variant is not a precomputed request (%q)", section, v.key, msg)
		}
		doc, err := deps.allTimeDoc(ctx, s, req, now)
		if err != nil {
			return nil, fmt.Errorf("all-time %s %s: %w", section, v.key, err)
		}
		docs = append(docs, store.AnalyticsPrecomputedDoc{Key: v.key, Document: doc})
		if hook := allTimeSpendAfterVariant; hooked && hook != nil {
			if err := hook(i+1, v.key); err != nil {
				return nil, fmt.Errorf("all-time %s %s: %w", section, v.key, err)
			}
		}
	}
	return docs, nil
}

// allTimeDoc runs the live builder of req's section and encodes its DTO. A Capacity document
// carries no gauges member: they are read live at serving time.
func (d *analyticsDeps) allTimeDoc(ctx context.Context, s *store.AnalyticsSnapshot, req analyticsRequest, now time.Time) ([]byte, error) {
	var dto any
	var err error
	switch req.section {
	case analytics.SectionSpend:
		dto, err = d.spend(ctx, s, req, now)
	case analytics.SectionReliability:
		dto, err = d.reliability(ctx, s, req, now)
	case analytics.SectionQuality:
		dto, err = d.quality(ctx, s, req, now)
	case analytics.SectionFlow:
		dto, err = d.flow(ctx, s, req, now)
	case analytics.SectionCapacity:
		var c apitypes.AnalyticsCapacityDTO
		if c, err = d.capacityHistory(ctx, s, req, now); err != nil {
			return nil, err
		}
		return encodeCapacityWithoutGauges(c)
	default:
		return nil, fmt.Errorf("section %q is not stored", req.section)
	}
	if err != nil {
		return nil, err
	}
	doc, err := json.Marshal(dto)
	if err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}
	return doc, nil
}

// encodeCapacityWithoutGauges encodes a Capacity DTO and removes only its final top-level gauges
// member, keeping every other byte. Gauges is the last field of the DTO; the removal is checked
// against the encoding of the zero-valued member instead of being searched for.
func encodeCapacityWithoutGauges(c apitypes.AnalyticsCapacityDTO) ([]byte, error) {
	full, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode: %w", err)
	}
	g, err := json.Marshal(c.Gauges)
	if err != nil {
		return nil, fmt.Errorf("encode gauges: %w", err)
	}
	tail := append(append([]byte(`,"gauges":`), g...), '}')
	if !bytes.HasSuffix(full, tail) {
		return nil, errors.New("capacity document does not end with its gauges member")
	}
	return append(full[:len(full)-len(tail):len(full)-len(tail)], '}'), nil
}
