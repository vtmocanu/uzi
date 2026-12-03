package store_test

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: tests of the PR outcomes statements' text and the typed document, none of which
// need a database.

func prOutcomesSQLBlocks(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("queries/analytics_pr_outcomes.sql")
	if err != nil {
		t.Fatal(err)
	}
	file := string(raw)
	blocks := map[string]string{}
	parts := regexp.MustCompile(`(?m)^-- name: (\w+) :\w+$`).FindAllStringSubmatchIndex(file, -1)
	for i, m := range parts {
		end := len(file)
		if i+1 < len(parts) {
			end = parts[i+1][0]
		}
		blocks[file[m[2]:m[3]]] = file[m[0]:end]
	}
	return blocks
}

// TestAnalyticsPROutcomesStatementsDoNotDrift: the owner and all-scope statements are kept
// textually identical except for the lines marked owner-only, and those lines are exactly the
// connection-owner join and the run owner predicate.
func TestAnalyticsPROutcomesStatementsDoNotDrift(t *testing.T) {
	blocks := prOutcomesSQLBlocks(t)
	owner, all := blocks["AnalyticsOwnerPROutcomes"], blocks["AnalyticsAllPROutcomes"]
	if owner == "" || all == "" || len(blocks) != 2 {
		t.Fatalf("want exactly the owner and all statement blocks, got %d (owner %t, all %t)", len(blocks), owner != "", all != "")
	}
	norm := func(block string) string {
		var out []string
		for i, line := range strings.Split(block, "\n") {
			if i == 0 || strings.HasSuffix(line, "-- owner-only") {
				continue // the "-- name:" line, or a line only the owner statement has
			}
			out = append(out, strings.TrimRight(line, " "))
		}
		return strings.TrimSpace(strings.Join(out, "\n"))
	}
	o, a := norm(owner), norm(all)
	if o != a {
		ol, al := strings.Split(o, "\n"), strings.Split(a, "\n")
		for i := 0; i < len(ol) && i < len(al); i++ {
			if ol[i] != al[i] {
				t.Fatalf("PR outcomes statements drifted at normalised line %d:\n owner: %s\n all:   %s", i+1, ol[i], al[i])
			}
		}
		t.Fatalf("PR outcomes statements drifted in length: %d vs %d lines", len(ol), len(al))
	}
	tagged := func(block string) (ownerOnly, other []string) {
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			if strings.Contains(line, "-- owner-only") {
				ownerOnly = append(ownerOnly, line)
			}
			if strings.Contains(line, "-- all-only") {
				other = append(other, line)
			}
		}
		return ownerOnly, other
	}
	// The tagged lines are exactly these, by content: the connection-owner join is an INNER join
	// (a LEFT join would admit another owner's connection), and a new owner-only predicate
	// changes the statement's meaning and must be added here on purpose.
	wantOwnerOnly := []string{
		"JOIN forge_connections fc ON fc.id = rp.connection_id AND fc.user_id = @user_id::uuid  -- owner-only",
		"AND r.user_id = @user_id::uuid  -- owner-only",
	}
	gotOO, gotAO := tagged(owner)
	if !reflect.DeepEqual(gotOO, wantOwnerOnly) || len(gotAO) != 0 {
		t.Errorf("owner statement tagged lines:\n owner-only %q\nwant %q and no all-only", gotOO, wantOwnerOnly)
	}
	gotOO, gotAO = tagged(all)
	if len(gotOO) != 0 || len(gotAO) != 0 {
		t.Errorf("all statement has tagged lines: %q %q", gotOO, gotAO)
	}
	if strings.Contains(all, "@user_id") {
		t.Error("all-scope statement references @user_id")
	}
	// The generated constants (what actually runs) carry the same scope predicates.
	for _, want := range []string{`fc\.user_id = \$\d+`, `r\.user_id = \$\d+`} {
		if !regexp.MustCompile(want).MatchString(store.AnalyticsOwnerPROutcomesSQL) {
			t.Errorf("generated owner statement lacks %s", want)
		}
		if loc := regexp.MustCompile(want).FindString(store.AnalyticsAllPROutcomesSQL); loc != "" {
			t.Errorf("generated all-scope statement binds a user: %q", loc)
		}
	}
	if loc := regexp.MustCompile(`user_id = \$\d+`).FindString(store.AnalyticsAllPROutcomesSQL); loc != "" {
		t.Errorf("generated all-scope statement binds a user: %q", loc)
	}
}

const analyticsPROutcomesDocLiteral = `{
  "history_start": "2026-11-02T09:30:00.123456Z",
  "buckets": [
    {"index": 0, "merged": 3, "merged_provider": 2, "merged_fallback": 1, "closed": 1, "closed_provider": 1, "closed_fallback": 0, "bootstrap_merged": 0, "bootstrap_closed": 2},
    {"index": 1, "merged": 0, "merged_provider": 0, "merged_fallback": 0, "closed": 0, "closed_provider": 0, "closed_fallback": 0, "bootstrap_merged": 1, "bootstrap_closed": 0}
  ],
  "merge_days": 2,
  "run_end": {"measured": 2, "no_run_end": 1, "p50": 200.5, "p90": 840, "provider": 1, "observation_fallback": 1}
}`

func TestDecodeAnalyticsPROutcomesDoc(t *testing.T) {
	doc, err := store.DecodeAnalyticsPROutcomesDoc([]byte(analyticsPROutcomesDocLiteral))
	if err != nil {
		t.Fatalf("a valid document did not decode: %v", err)
	}
	if doc.HistoryStart == nil || *doc.HistoryStart != "2026-11-02T09:30:00.123456Z" || doc.MergeDays != 2 || len(doc.Buckets) != 2 {
		t.Fatalf("decoded %+v", doc)
	}
	want := store.AnalyticsPROutcomesBucket{Index: 0, Merged: 3, MergedProvider: 2, MergedFallback: 1, Closed: 1, ClosedProvider: 1, BootstrapClosed: 2}
	if doc.Buckets[0] != want {
		t.Errorf("bucket 0 = %+v, want %+v", doc.Buckets[0], want)
	}
	p50, p90 := 200.5, 840.0
	if re := doc.RunEnd; re.Measured != 2 || re.NoRunEnd != 1 || re.P50 == nil || *re.P50 != p50 || re.P90 == nil || *re.P90 != p90 || re.Provider != 1 || re.ObservationFallback != 1 {
		t.Errorf("run_end = %+v", re)
	}
	emptyRunEnd, err := store.DecodeAnalyticsPROutcomesDoc([]byte(`{"history_start": null, "buckets": [], "merge_days": 0, "run_end": {"measured": 0, "no_run_end": 0, "p50": null, "p90": null, "provider": 0, "observation_fallback": 0}}`))
	if err != nil || emptyRunEnd.RunEnd.P50 != nil || emptyRunEnd.RunEnd.P90 != nil {
		t.Errorf("null run_end percentiles must decode to nil: %+v %v", emptyRunEnd, err)
	}
	nullStart, err := store.DecodeAnalyticsPROutcomesDoc([]byte(`{"history_start": null, "buckets": [], "merge_days": 0, "run_end": {"measured": 0, "no_run_end": 0, "p50": null, "p90": null, "provider": 0, "observation_fallback": 0}}`))
	if err != nil || nullStart.HistoryStart != nil {
		t.Errorf("a null history_start must decode to nil: %+v %v", nullStart, err)
	}
}

func TestDecodeAnalyticsPROutcomesDocRejectsUnknownKeyAndTrailingData(t *testing.T) {
	withUnknownTop := strings.Replace(analyticsPROutcomesDocLiteral, `"merge_days": 2`, `"merge_days": 2, "extra": 1`, 1)
	withUnknownRunEnd := strings.Replace(analyticsPROutcomesDocLiteral, `"measured": 2,`, `"measured": 2, "p99": 1,`, 1)
	withUnknownBucket := strings.Replace(analyticsPROutcomesDocLiteral, `"index": 1,`, `"index": 1, "run_end": 5,`, 1)
	for name, raw := range map[string]string{
		"unknown top-level key": withUnknownTop,
		"unknown run_end key":   withUnknownRunEnd,
		"unknown bucket key":    withUnknownBucket,
		"trailing data":         analyticsPROutcomesDocLiteral + ` {}`,
		"trailing garbage":      analyticsPROutcomesDocLiteral + `x`,
		"null document":         `null`,
		"missing closed count":  strings.Replace(analyticsPROutcomesDocLiteral, `"closed": 1, `, ``, 1),
		"null closed count":     strings.Replace(analyticsPROutcomesDocLiteral, `"closed": 1,`, `"closed": null,`, 1),
		"missing merge_days":    strings.Replace(analyticsPROutcomesDocLiteral, `"merge_days": 2,`, ``, 1),
		"null buckets":          `{"history_start": null, "buckets": null, "merge_days": 0, "run_end": {"measured": 0, "no_run_end": 0, "p50": null, "p90": null, "provider": 0, "observation_fallback": 0}}`,
		"missing history_start": strings.Replace(analyticsPROutcomesDocLiteral, `"history_start": "2026-11-02T09:30:00.123456Z",`, ``, 1),
		"missing run_end":       `{"history_start": null, "buckets": [], "merge_days": 0}`,
		"null run_end":          `{"history_start": null, "buckets": [], "merge_days": 0, "run_end": null}`,
		"missing p50":           strings.Replace(analyticsPROutcomesDocLiteral, `"p50": 200.5, `, ``, 1),
		"null measured":         strings.Replace(analyticsPROutcomesDocLiteral, `"measured": 2,`, `"measured": null,`, 1),
	} {
		if _, err := store.DecodeAnalyticsPROutcomesDoc([]byte(raw)); err == nil {
			t.Errorf("%s: decoded without error", name)
		}
	}
}
