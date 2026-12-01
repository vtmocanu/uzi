package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/analyticsprecompute"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: the stored all-time Spend, Quality and Flow documents carry the same PR outcomes the live
// builder computes, including the retention horizon taken from the configured retention at the build
// instant. Calendar year 2002 is this file's own: every other test's runs are later, so this
// fixture's earliest run is the earliest run of the all-users scope and its buckets stay weekly,
// whatever else the shared database holds (the retention test of analytics_pr_outcomes_livedb_test.go
// uses 2001 for the same reason).

const prStoredYear = 2002

// prSection finds one registered stored section by name.
func prSection(t *testing.T, retention time.Duration, name string) analyticsprecompute.Section {
	t.Helper()
	for _, s := range AllTimeSections(retention) {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no stored section %q", name)
	return analyticsprecompute.Section{}
}

// prBucketContaining is the index of the envelope bucket holding at.
func prBucketContaining(t *testing.T, env apitypes.AnalyticsEnvelopeDTO, at time.Time) int {
	t.Helper()
	for i, b := range env.Buckets {
		if !at.Before(b.Start) && at.Before(b.End) {
			return i
		}
	}
	t.Fatalf("no bucket holds %v", at)
	return -1
}

// Every stored Spend, Quality and Flow variant, built through the registry with a retention r and served by
// the real route, equals the live encoding of the same request at the same instant with the same r.
// The seeded close in a bucket wholly before T-r is still present in the table: the stored document
// reports it retention_trimmed (null, out of the close sums), and the same section built with
// retention off counts it. The two merged PRs each have a delivery run that ended before the merge,
// so the stored Flow document carries a measured run_end_to_merge.
// Mutation caught: a stored build that drops the retention (horizon from a zero retention), a memo
// that shares a result across different horizons, or a stored document that differs from the live one.
func TestAllTimeStoredBytesMatchLiveRoutePROutcomesLiveDB(t *testing.T) {
	f := newAnFixture(t, prStoredYear)
	scReset(t, f)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	const retention = 10 * 24 * time.Hour
	f.h.analyticsDeps.historyRetention = retention
	admin, a := f.user(true), f.user(false)
	repo, _ := f.repoOwnedBy(a, "prstored")
	ctx := context.Background()
	T := f.now
	horizon := T.Add(-retention)

	earliest := T.AddDate(0, 0, -40)
	seen := T.AddDate(0, 0, -39)
	closeOld := T.AddDate(0, 0, -30) // wholly before the horizon, still present
	mergeOld := T.AddDate(0, 0, -20)
	closeNew := T.AddDate(0, 0, -3)
	mergeNew := T.AddDate(0, 0, -2)
	prRun(f, a, repo, 2000, earliest, "")
	prRun(f, a, repo, 2001, earliest.Add(time.Hour), "")
	prRun(f, a, repo, 2002, earliest.Add(time.Hour), "")
	prSeed(f, repo, 2000, seen, "merged", prOpened(seen),
		prCloseProvider(closeOld), prReopen(closeOld.Add(time.Hour)), prMergeProvider(mergeOld))
	prSeed(f, repo, 2001, seen, "closed", prOpened(seen), prCloseProvider(closeNew))
	prSeed(f, repo, 2002, seen, "merged", prOpened(seen), prMergeObserved(mergeNew))
	prAssertNoEventAfterHead(f, repo)

	type variant struct {
		section string
		v       allTimeVariant
		live    []byte
	}
	var all []variant
	docs := map[string][]store.AnalyticsPrecomputedDoc{}
	var docsOff map[string][]store.AnalyticsPrecomputedDoc
	var counter int64
	sess := apOpenSession(t, f)
	err := sess.RunBuild(ctx, func(ctx context.Context, s *store.AnalyticsSnapshot, c int64) error {
		counter = c
		docsOff = map[string][]store.AnalyticsPrecomputedDoc{}
		for _, section := range []string{analytics.SectionSpend, analytics.SectionQuality, analytics.SectionFlow} {
			for _, v := range allTimeVariants(section) {
				req, msg := parseAnalyticsRequest(v.query, true, section, uuid.Nil, true)
				if msg != "" || !req.precomputed {
					t.Errorf("%s %s: parse %q precomputed=%v", section, v.key, msg, req.precomputed)
					continue
				}
				all = append(all, variant{section, v, scLive(t, f, ctx, s, req, T)})
			}
			d, err := prSection(t, retention, section).Build(ctx, s, T)
			if err != nil {
				return err
			}
			docs[section] = d
			if docsOff[section], err = prSection(t, 0, section).Build(ctx, s, T); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, section := range []string{analytics.SectionSpend, analytics.SectionQuality, analytics.SectionFlow} {
		if err := sess.Publish(ctx, section, counter, T, docs[section]); err != nil {
			t.Fatalf("publish %s: %v", section, err)
		}
	}
	apCloseOK(t, sess)
	if len(all) != 27 {
		t.Fatalf("%d variants, want 27 (25 spend + 1 quality + 1 flow)", len(all))
	}

	var servedSpend, servedQuality, servedFlow []byte
	for _, a := range all {
		rec := f.cookie(admin, scVariantPath(a.section, a.v))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %.300s", a.section, a.v.key, rec.Code, rec.Body.String())
		}
		served := scWithoutMembers(t, rec.Body.Bytes(), "snapshot")
		if !bytes.Equal(served, a.live) {
			n := 0
			for n < len(served) && n < len(a.live) && served[n] == a.live[n] {
				n++
			}
			t.Fatalf("%s %s: served differs from live at byte %d\n served: %.160s\n live:   %.160s",
				a.section, a.v.key, n, served[max(0, n-60):], a.live[max(0, n-60):])
		}
		if a.v.key == allTimeSpendKey("usage_model", "repo") {
			servedSpend = served
		}
		if a.section == analytics.SectionQuality {
			servedQuality = served
		}
		if a.section == analytics.SectionFlow {
			servedFlow = served
		}
	}

	// The stored Spend and Quality documents carry the retention-aware PR outcomes.
	var spend apitypes.AnalyticsSpendDTO
	if err := json.Unmarshal(servedSpend, &spend); err != nil || spend.PROutcomes == nil {
		t.Fatalf("stored spend: %v pr_outcomes=%v", err, spend.PROutcomes)
	}
	var quality apitypes.AnalyticsQualityDTO
	if err := json.Unmarshal(servedQuality, &quality); err != nil || quality.PROutcomes == nil {
		t.Fatalf("stored quality: %v pr_outcomes=%v", err, quality.PROutcomes)
	}
	// The stored Flow document carries the run end to merge of the two merges in the window: PR 2000
	// merged 20 days before T after a run that ended 40 days before T less 1 hour (20 days less 1
	// hour), and PR 2002 merged 2 days before T after a run that ended 40 days before T less 2 hours
	// (38 days less 2 hours); the p50 is their mean, 29 days less 90 minutes = 2500200 seconds.
	var flow apitypes.AnalyticsFlowDTO
	if err := json.Unmarshal(servedFlow, &flow); err != nil || flow.RunEndToMerge == nil {
		t.Fatalf("stored flow: %v run_end_to_merge=%v", err, flow.RunEndToMerge)
	}
	prWantRunEnd(t, "stored flow", flow.RunEndToMerge, 2, 0, 1, 1)
	prWantSeconds(t, "stored flow p50", flow.RunEndToMerge.P50Seconds, 2500200)
	check := func(label string, env apitypes.AnalyticsEnvelopeDTO, pr *apitypes.AnalyticsPROutcomesDTO) {
		t.Helper()
		if len(pr.Buckets) != len(env.Buckets) {
			t.Fatalf("%s: %d pr buckets for %d envelope buckets", label, len(pr.Buckets), len(env.Buckets))
		}
		old := pr.Buckets[prBucketContaining(t, env, closeOld)].Closed
		if old.Value != nil || old.Coverage != "retention_trimmed" || old.Reason == nil || *old.Reason != "retention_trimmed" {
			t.Fatalf("%s: the old close's bucket = %+v, want retention_trimmed with a null value", label, old)
		}
		if c := pr.Buckets[prBucketContaining(t, env, horizon)].Closed; c.Coverage != "partial" {
			t.Fatalf("%s: the horizon's bucket closed coverage = %q, want partial", label, c.Coverage)
		}
		if c := pr.Buckets[prBucketContaining(t, env, closeNew)].Closed; c.Value == nil || *c.Value != 1 {
			t.Fatalf("%s: the retained close's bucket = %+v, want 1", label, c)
		}
		if c := pr.Buckets[prBucketContaining(t, env, mergeOld)].Merged; c.Value == nil || *c.Value != 1 {
			t.Fatalf("%s: the old merge's bucket = %+v: a first merge is never trimmed", label, c)
		}
		if pr.ClosedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 1}) {
			t.Fatalf("%s: closed_time_sources = %+v, want only the retained close", label, pr.ClosedTimeSources)
		}
		if pr.ClosedStart == nil || !pr.ClosedStart.Equal(horizon) {
			t.Fatalf("%s: closed_start = %v, want the horizon %v", label, pr.ClosedStart, horizon)
		}
	}
	check("spend", spend.AnalyticsEnvelopeDTO, spend.PROutcomes)
	check("quality", quality.AnalyticsEnvelopeDTO, quality.PROutcomes)

	// Retention off counts the same close.
	var off apitypes.AnalyticsSpendDTO
	for _, d := range docsOff[analytics.SectionSpend] {
		if d.Key == allTimeSpendKey("usage_model", "repo") {
			if err := json.Unmarshal(d.Document, &off); err != nil {
				t.Fatal(err)
			}
		}
	}
	if off.PROutcomes == nil {
		t.Fatal("retention-off spend document has no pr_outcomes")
	}
	c := off.PROutcomes.Buckets[prBucketContaining(t, off.AnalyticsEnvelopeDTO, closeOld)].Closed
	if c.Value == nil || *c.Value != 1 || c.Coverage == "retention_trimmed" {
		t.Fatalf("retention off: the old close's bucket = %+v, want it counted", c)
	}
	if off.PROutcomes.ClosedStart == nil || !off.PROutcomes.ClosedStart.Equal(seen) {
		t.Fatalf("retention off: closed_start = %v, want history_start %v", off.PROutcomes.ClosedStart, seen)
	}
}
