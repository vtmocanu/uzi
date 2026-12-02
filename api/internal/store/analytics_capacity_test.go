package store_test

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4731: tests of the Capacity statements' text and the typed document, none of which
// need a database.

// capacityStatements are the eight generated statement texts by name.
func capacityStatements() map[string]string {
	return map[string]string{
		"AnalyticsOwnerCapacity":        store.AnalyticsOwnerCapacitySQL,
		"AnalyticsAllCapacity":          store.AnalyticsAllCapacitySQL,
		"AnalyticsOwnerAnthropicGauges": store.AnalyticsOwnerAnthropicGaugesSQL,
		"AnalyticsAllAnthropicGauges":   store.AnalyticsAllAnthropicGaugesSQL,
		"AnalyticsOwnerCodexGauges":     store.AnalyticsOwnerCodexGaugesSQL,
		"AnalyticsAllCodexGauges":       store.AnalyticsAllCodexGaugesSQL,
		// Issue #4893: the sampled slots pair.
		"AnalyticsOwnerCapacitySlots": store.AnalyticsOwnerCapacitySlotsSQL,
		"AnalyticsAllCapacitySlots":   store.AnalyticsAllCapacitySlotsSQL,
		// Issue #4894: the recorded provider usage-limit history pairs.
		"AnalyticsOwnerAnthropicHeadroom": store.AnalyticsOwnerAnthropicHeadroomSQL,
		"AnalyticsAllAnthropicHeadroom":   store.AnalyticsAllAnthropicHeadroomSQL,
		"AnalyticsOwnerCodexHeadroom":     store.AnalyticsOwnerCodexHeadroomSQL,
		"AnalyticsAllCodexHeadroom":       store.AnalyticsAllCodexHeadroomSQL,
	}
}

// capacitySQLBlocks returns each "-- name: X" block of queries/analytics_capacity.sql, keyed by
// name. The drift test reads the file, not the generated constants, because sqlc numbers the
// parameters per statement ($3 in one, $2 in the other).
func capacitySQLBlocks(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("queries/analytics_capacity.sql")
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

func TestAnalyticsCapacityStatementsDoNotReferenceWorkersOrClocks(t *testing.T) {
	for name, sql := range capacityStatements() {
		for _, c := range []struct{ what, pattern string }{
			{"workers", `(?i)\bworkers\b`},
			{"now()", `(?i)\bnow\s*\(`},
			{"clock_timestamp", `(?i)clock_timestamp`},
			{"generate_series", `(?i)generate_series`},
			{"date_trunc", `(?i)date_trunc`},
		} {
			if regexp.MustCompile(c.pattern).MatchString(sql) {
				t.Errorf("%s references %s", name, c.what)
			}
		}
	}
}

// TestAnalyticsCapacityStatementsDoNotDrift: the owner and all-scope historical statements are
// kept textually identical except for the lines tagged owner-only (ADR-1184 D1 keeps them
// separate statements; this keeps two large documents from diverging).
func TestAnalyticsCapacityStatementsDoNotDrift(t *testing.T) {
	blocks := capacitySQLBlocks(t)
	owner, all := blocks["AnalyticsOwnerCapacity"], blocks["AnalyticsAllCapacity"]
	if owner == "" || all == "" {
		t.Fatal("missing Capacity statement block")
	}
	requireNoCapacityDrift(t, owner, all)
	tagged := taggedOwnerOnlyLines
	// Two population branches and the usage-wait scan: exactly the user predicate, three times.
	got := tagged(owner)
	if len(got) != 3 {
		t.Fatalf("owner statement tagged lines = %q, want three user predicates", got)
	}
	for _, l := range got {
		if l != "AND r.user_id = @user_id::uuid  -- owner-only" {
			t.Errorf("owner-only line %q is not the user predicate", l)
		}
	}
	if got := tagged(all); len(got) != 0 {
		t.Errorf("all statement carries owner-only lines: %q", got)
	}
	if strings.Contains(all, "@user_id") {
		t.Error("all-scope statement filters on r.user_id")
	}
	// Every scan of runs carries the shared applicable predicate and literal status lists.
	for name, sql := range map[string]string{"owner": owner, "all": all} {
		if n := strings.Count(sql, "r.kind <> 'chat' AND NOT r.cross_check_lane"); n != 3 {
			t.Errorf("%s: ordinary-lane predicate appears %d times, want 3 (two population branches and the usage-wait scan)", name, n)
		}
		if n := strings.Count(sql, "r.kind = ANY(@kinds::text[])"); n != 3 {
			t.Errorf("%s: kinds predicate appears %d times, want 3", name, n)
		}
		for _, lit := range []string{
			"r.status IN ('completed', 'failed', 'cancelled')",
			"r.status NOT IN ('completed', 'failed', 'cancelled')",
		} {
			if n := strings.Count(sql, lit); n != 1 {
				t.Errorf("%s: %q appears %d times, want 1 (literal lists keep the partial indexes usable)", name, lit, n)
			}
		}
	}
}

// normalizeCapacityBlock drops the "-- name:" line and every line tagged owner-only, and trims
// trailing space, so an owner block and its all-scope twin compare equal when they have not drifted.
func normalizeCapacityBlock(block string) string {
	var out []string
	for i, line := range strings.Split(block, "\n") {
		if i == 0 || strings.HasSuffix(line, "-- owner-only") {
			continue // the "-- name:" line, or a line only the owner statement has
		}
		out = append(out, strings.TrimRight(line, " "))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// requireNoCapacityDrift fails unless the two blocks are textually identical apart from the
// owner-only lines.
func requireNoCapacityDrift(t *testing.T, owner, all string) {
	t.Helper()
	if o, a := normalizeCapacityBlock(owner), normalizeCapacityBlock(all); o != a {
		ol, al := strings.Split(o, "\n"), strings.Split(a, "\n")
		for i := 0; i < len(ol) && i < len(al); i++ {
			if ol[i] != al[i] {
				t.Fatalf("Capacity statements drifted at normalised line %d:\n owner: %s\n all:   %s", i+1, ol[i], al[i])
			}
		}
		t.Fatalf("Capacity statements drifted in length: %d vs %d lines", len(ol), len(al))
	}
}

// taggedOwnerOnlyLines returns the trimmed lines of block that carry the owner-only tag.
func taggedOwnerOnlyLines(block string) []string {
	var out []string
	for _, line := range strings.Split(block, "\n") {
		if strings.Contains(line, "-- owner-only") {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

// normalizeSlotsBlock drops the "-- name:" line and every line tagged owner-only or all-only, and
// trims trailing space, so the slots owner block and its all-scope twin compare equal when they
// have not drifted.
func normalizeSlotsBlock(block string) string {
	var out []string
	for i, line := range strings.Split(block, "\n") {
		if i == 0 || strings.HasSuffix(line, "-- owner-only") || strings.HasSuffix(line, "-- all-only") {
			continue
		}
		out = append(out, strings.TrimRight(line, " "))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// taggedLinesWith returns the trimmed lines of block that carry the given tag comment.
func taggedLinesWith(block, tag string) []string {
	var out []string
	for _, line := range strings.Split(block, "\n") {
		if strings.Contains(line, tag) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

// TestAnalyticsCapacitySlotsStatementsDoNotDrift: the sampled-slots pair is kept textually
// identical except for the six lines tagged owner-only (the user equality of the sample scan, the
// two row-comparison bounds and the user-first ORDER BY of the history_start subquery, and the user
// equality and the row-comparison upper bound of the outside-calendar count) and the two all-only
// lines (the history_start ORDER BY and the count's plain outside_before bound). The owner
// statement carries no plain bucket_start < outside_before line, which would hand the planner a
// bound for the bucket_start index, so the exact lines are pinned.
func TestAnalyticsCapacitySlotsStatementsDoNotDrift(t *testing.T) {
	blocks := capacitySQLBlocks(t)
	owner, all := blocks["AnalyticsOwnerCapacitySlots"], blocks["AnalyticsAllCapacitySlots"]
	if owner == "" || all == "" {
		t.Fatal("missing Capacity slots statement block")
	}
	if o, a := normalizeSlotsBlock(owner), normalizeSlotsBlock(all); o != a {
		ol, al := strings.Split(o, "\n"), strings.Split(a, "\n")
		for i := 0; i < len(ol) && i < len(al); i++ {
			if ol[i] != al[i] {
				t.Fatalf("Capacity slots statements drifted at normalised line %d:\n owner: %s\n all:   %s", i+1, ol[i], al[i])
			}
		}
		t.Fatalf("Capacity slots statements drifted in length: %d vs %d lines", len(ol), len(al))
	}
	wantOwnerOnly := []string{
		"AND s.user_id = @user_id::uuid  -- owner-only",
		"AND (s.user_id, s.bucket_start) >= (@user_id::uuid, '-infinity'::timestamptz)  -- owner-only",
		"AND (s.user_id, s.bucket_start) < (@user_id::uuid, @now::timestamptz)  -- owner-only",
		"ORDER BY s.user_id, s.bucket_start  -- owner-only",
		"AND s.user_id = @user_id::uuid  -- owner-only",
		"AND (s.user_id, s.bucket_start) < (@user_id::uuid, @outside_before::timestamptz)  -- owner-only",
	}
	if got := taggedLinesWith(owner, "-- owner-only"); !reflect.DeepEqual(got, wantOwnerOnly) {
		t.Errorf("owner slots statement owner-only lines (%d):\n got  %q\n want %q (6)", len(got), got, wantOwnerOnly)
	}
	if got := taggedLinesWith(owner, "-- all-only"); len(got) != 0 {
		t.Errorf("owner slots statement carries all-only lines: %q", got)
	}
	wantAllOnly := []string{
		"ORDER BY s.bucket_start  -- all-only",
		"AND s.bucket_start < @outside_before::timestamptz  -- all-only",
	}
	if got := taggedLinesWith(all, "-- all-only"); !reflect.DeepEqual(got, wantAllOnly) {
		t.Errorf("all slots statement all-only lines (%d):\n got  %q\n want %q (2)", len(got), got, wantAllOnly)
	}
	if got := taggedLinesWith(all, "-- owner-only"); len(got) != 0 {
		t.Errorf("all slots statement carries owner-only lines: %q", got)
	}
	if strings.Contains(all, "@user_id") {
		t.Error("all-scope slots statement filters on user_id")
	}
}

// slotsFilterByAlias maps each aggregate alias of sql to its FILTER clause, for the lines of the
// form "<aggregate> FILTER (WHERE ...) AS alias".
func slotsFilterByAlias(sql string) map[string]string {
	out := map[string]string{}
	re := regexp.MustCompile(`FILTER \((WHERE [^\n]*?)\)(?:, 0\))? AS (\w+)`)
	for _, m := range re.FindAllStringSubmatch(sql, -1) {
		out[m[2]] = m[1]
	}
	return out
}

// TestAnalyticsCapacitySlotsAggregatesShareTheirPopulationFilters pins, at text level, that every
// use sum is taken over exactly the grid points that use_slots counts, and that the capacity sum
// is taken over exactly the capacity points: a percentage built from different point sets is wrong
// where coverage is uneven (PRD 4893 section 4).
func TestAnalyticsCapacitySlotsAggregatesShareTheirPopulationFilters(t *testing.T) {
	for _, name := range []string{"AnalyticsOwnerCapacitySlots", "AnalyticsAllCapacitySlots"} {
		sql := capacityStatements()[name]
		f := slotsFilterByAlias(sql)
		useFilter := f["use_slots"]
		if useFilter != "WHERE gp.unknown_cap = 0 AND gp.unattributed = 0" {
			t.Errorf("%s: use_slots filter = %q", name, useFilter)
		}
		for _, alias := range []string{"use_cap_sum", "use_ordinary_sum", "use_cross_check_sum", "use_chat_sum"} {
			if f[alias] != useFilter {
				t.Errorf("%s: %s filter = %q, want the use_slots filter %q", name, alias, f[alias], useFilter)
			}
		}
		if f["capacity_slots"] != "WHERE gp.unknown_cap = 0" || f["capacity_cap_sum"] != f["capacity_slots"] {
			t.Errorf("%s: capacity filters = %q / %q, want WHERE gp.unknown_cap = 0 on both", name, f["capacity_slots"], f["capacity_cap_sum"])
		}
		// A point-level cap or occupancy sum counts only online samples with a known cap, and the
		// occupancy and use-cap sums also require an attributed (owner) sample.
		const capacity = "s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL"
		for alias, wantAttr := range map[string]bool{
			"cap_sum": false, "point_use_cap_sum": true, "ordinary_sum": true, "cross_check_sum": true, "chat_sum": true,
		} {
			want := "WHERE " + capacity
			if wantAttr {
				want += " AND s.attribution = 'owner'"
			}
			if got := f[alias]; got != want {
				t.Errorf("%s: point sum %s filter = %q, want %q", name, alias, got, want)
			}
		}
	}
}

// TestAnalyticsCapacitySlotsEveryHistoryReadIsBoundedAboveByNow: each of the three reads of
// worker_capacity_samples (the grid-point scan, the history_start subquery and the outside count)
// carries the exact strict bound s.bucket_start < now. It checks the GENERATED constants, where the
// named parameter is a positional $N; the ordinal is read from the bucket CTE's own LEAST(.., now).
// A dropped predicate or a "<=" leaves fewer than three literal matches.
func TestAnalyticsCapacitySlotsEveryHistoryReadIsBoundedAboveByNow(t *testing.T) {
	for _, name := range []string{"AnalyticsOwnerCapacitySlots", "AnalyticsAllCapacitySlots"} {
		sql := capacityStatements()[name]
		m := regexp.MustCompile(`LEAST\(t\.e, (\$\d+)::timestamptz\)`).FindStringSubmatch(sql)
		if m == nil {
			t.Fatalf("%s: no LEAST(t.e, $N::timestamptz) in the bucket CTE", name)
		}
		bound := "s.bucket_start < " + m[1] + "::timestamptz"
		const read = "FROM worker_capacity_samples s"
		if n := strings.Count(sql, read); n != 3 {
			t.Fatalf("%s: %d reads of worker_capacity_samples, want 3", name, n)
		}
		for i, seg := range strings.Split(sql, read)[1:] {
			// A read's WHERE clause ends at the next closing parenthesis or GROUP BY.
			end := len(seg)
			for _, stop := range []string{")", "GROUP BY"} {
				if j := strings.Index(seg, stop); j >= 0 && j < end {
					end = j
				}
			}
			if !strings.Contains(seg[:end], bound) {
				t.Errorf("%s: read %d of worker_capacity_samples lacks %q:\n%s", name, i+1, bound, seg[:end])
			}
		}
		if n := strings.Count(sql, bound); n != 3 {
			t.Errorf("%s: %q appears %d times, want 3", name, bound, n)
		}
	}
}

// between returns the text of s from the first occurrence of from to the end of the first
// occurrence of to after it, or fails.
func between(t *testing.T, what, s, from, to string) string {
	t.Helper()
	i := strings.Index(s, from)
	if i < 0 {
		t.Fatalf("%s: %q not found", what, from)
	}
	j := strings.Index(s[i:], to)
	if j < 0 {
		t.Fatalf("%s: %q not found after %q", what, to, from)
	}
	return s[i : i+j+len(to)]
}

// trimLines trims the leading and trailing space of every line, so a block copied into a CTE at
// another indentation still compares equal on content.
func trimLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.Join(lines, "\n")
}

func TestAnalyticsCapacityAnthropicGaugesCopyTheCanonicalReadingJoin(t *testing.T) {
	canon := store.ListRateLimitsForUserSQL
	join := between(t, "ListRateLimitsForUser", canon, "LEFT JOIN anthropic_rate_limits rl", "rl.enablement_rev = s.enablement_rev")
	pred := between(t, "ListRateLimitsForUser", canon, "s.kind = 'anthropic_token'", "s.disabled_at IS NULL")
	for _, name := range []string{"AnalyticsOwnerAnthropicGauges", "AnalyticsAllAnthropicGauges"} {
		sql := capacityStatements()[name]
		if !strings.Contains(sql, join) {
			t.Errorf("%s lacks the canonical reading join:\n%s", name, join)
		}
		if !strings.Contains(sql, pred) {
			t.Errorf("%s lacks the canonical enabled-token predicate %q", name, pred)
		}
	}
}

func TestAnalyticsCapacityCodexGaugesCopyTheCanonicalFence(t *testing.T) {
	for _, c := range []struct {
		name, canonical, existsFrom string
	}{
		{"AnalyticsOwnerCodexGauges", store.GetCodexAccountRateLimitsOwnerSQL, "AND EXISTS ("},
		{"AnalyticsAllCodexGauges", store.ListCodexAccountRateLimitsAdminSQL, "WHERE EXISTS ("},
	} {
		sql := capacityStatements()[c.name]
		// The reading LEFT JOIN with its enablement_sig fence and the alias lateral are byte for
		// byte the canonical text (same indentation: both sit in the outer query).
		fence := between(t, c.canonical, c.canonical, "LEFT JOIN codex_account_rate_limits rl", ") al ON true")
		if !strings.Contains(sql, fence) {
			t.Errorf("%s lacks the canonical reading fence and alias lateral", c.name)
		}
		// The enabled-alias EXISTS sits inside the identity CTE at another indentation, so it
		// is compared line by line without leading space.
		canonExists := between(t, c.canonical, c.canonical, c.existsFrom, "us.disabled_at IS NULL\n"+indentOf(c.canonical, c.existsFrom)+")")
		cte := sql[:strings.Index(sql, "SELECT\n")]
		if !strings.Contains(trimLines(cte), trimLines(canonExists)) {
			t.Errorf("%s identity CTE lacks the canonical enabled-alias EXISTS:\n%s", c.name, canonExists)
		}
	}
}

// indentOf returns the leading whitespace of the line of s that starts with marker (after its
// own leading whitespace).
func indentOf(s, marker string) string {
	i := strings.Index(s, marker)
	start := strings.LastIndex(s[:i], "\n") + 1
	return s[start:i]
}

func TestAnalyticsCapacityGaugesOrderByUniqueKeyAndCapAtTwoHundredOne(t *testing.T) {
	for _, c := range []struct{ name, innerTail, outerTail string }{
		{"AnalyticsOwnerAnthropicGauges", "s.id ASC", "s.id ASC"},
		{"AnalyticsAllAnthropicGauges", "s.id ASC", "s.id ASC"},
		{"AnalyticsOwnerCodexGauges", "a.id", "a.id"},
		{"AnalyticsAllCodexGauges", "a.id ASC", "a.id ASC"},
	} {
		sql := capacityStatements()[c.name]
		if n := strings.Count(sql, "LIMIT 201"); n != 1 {
			t.Errorf("%s: LIMIT 201 appears %d times, want once, in the identity CTE", c.name, n)
		}
		cte := sql[:strings.Index(sql, "\n)\n")]
		if !strings.Contains(cte, "LIMIT 201") || !strings.Contains(cte, "ORDER BY") {
			t.Errorf("%s: identity CTE lacks its ORDER BY or LIMIT 201:\n%s", c.name, cte)
		}
		inner := regexp.MustCompile(`ORDER BY ([^\n]+)\n\s*LIMIT 201`).FindStringSubmatch(cte)
		if inner == nil || !strings.HasSuffix(inner[1], c.innerTail) {
			t.Errorf("%s: CTE ORDER BY %v does not end in the unique key %q", c.name, inner, c.innerTail)
		}
		outer := sql[strings.Index(sql, "\n)\n"):]
		outerOrder := regexp.MustCompile(`ORDER BY ([^\n]+)\n?$`).FindStringSubmatch(outer)
		if outerOrder == nil || !strings.HasSuffix(strings.TrimSpace(outerOrder[1]), c.outerTail) {
			t.Errorf("%s: outer ORDER BY %v does not end in the unique key %q", c.name, outerOrder, c.outerTail)
		}
	}
}

func TestAnalyticsCapacityGaugesSelectNoSecretOrErrorText(t *testing.T) {
	for name, sql := range capacityStatements() {
		for _, banned := range []string{"ciphertext", "attempt_error", "sealed", "provider_user_id", "workspace_account_id"} {
			if strings.Contains(sql, banned) {
				t.Errorf("%s mentions %q", name, banned)
			}
		}
	}
}

const capacityDocValid = `{"generated_at":"2026-11-25T12:00:00.000000Z",
 "population":{"candidates":3,"with_interval":2,"without_start":1,"invalid_interval":0,"end_from_status_since":1,"ongoing":1,"cross_check_kind_included":0},
 "occupancy":{"window":{"run_seconds":7200,"duration_seconds":86400,"average_concurrent_runs":0.083333,"reason":null},
   "buckets":[{"index":0,"run_seconds":0,"duration_seconds":0,"average_concurrent_runs":null,"reason":"zero_duration_bucket"}]},
 "usage_wait":{"window":{"index":0,"count":0,"n":0,"share":null,"reason":"no_applicable_runs"},"buckets":[]}}`

func TestDecodeAnalyticsCapacityDoc(t *testing.T) {
	doc, err := store.DecodeAnalyticsCapacityDoc([]byte(capacityDocValid))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Population.Candidates != 3 || doc.Population.EndFromStatusSince != 1 {
		t.Errorf("population %+v", doc.Population)
	}
	if got := doc.Occupancy.Window.AverageConcurrentRuns; got == nil || *got != 0.083333 {
		t.Errorf("window average = %v", got)
	}
	b := doc.Occupancy.Buckets[0]
	if b.AverageConcurrentRuns != nil || b.Reason == nil || *b.Reason != store.AnalyticsReasonZeroDurationBucket {
		t.Errorf("zero-duration bucket %+v", b)
	}
	if w := doc.UsageWait.Window; w.Share != nil || w.Reason == nil || *w.Reason != store.AnalyticsReasonNoApplicableRuns {
		t.Errorf("empty usage wait %+v", w)
	}
	if doc.UsageWait.Buckets == nil || len(doc.UsageWait.Buckets) != 0 {
		t.Errorf("zero buckets decoded as %#v, want an empty non-nil slice", doc.UsageWait.Buckets)
	}
}

func TestDecodeAnalyticsCapacityDocIsStrict(t *testing.T) {
	for _, c := range []struct{ name, doc string }{
		{"unknown top-level key", strings.Replace(capacityDocValid, `{"generated_at"`, `{"extra":1,"generated_at"`, 1)},
		{"unknown nested key", strings.Replace(capacityDocValid, `"ongoing":1`, `"ongoing":1,"extra":2`, 1)},
		{"unknown bucket key", strings.Replace(capacityDocValid, `"run_seconds":0,`, `"run_seconds":0,"extra":2,`, 1)},
		{"trailing data", capacityDocValid + ` {}`},
		{"wrong type", strings.Replace(capacityDocValid, `"candidates":3`, `"candidates":"3"`, 1)},
		{"not json", `nope`},
	} {
		if _, err := store.DecodeAnalyticsCapacityDoc([]byte(c.doc)); err == nil {
			t.Errorf("%s accepted", c.name)
		}
	}
}

func TestAnalyticsCapacityReasonSetIsClosed(t *testing.T) {
	got := []string{
		store.AnalyticsReasonZeroDurationBucket, store.AnalyticsReasonZeroDurationRange,
		store.AnalyticsReasonNoApplicableRuns, store.AnalyticsReasonNotTracked,
		store.AnalyticsReasonGaugeUnavailable, store.AnalyticsReasonVaultStatusUnavailable,
		store.AnalyticsReasonNotSelected, store.AnalyticsReasonSharedQuotaNotAttributable,
		store.AnalyticsReasonNoSamples, store.AnalyticsReasonNoCapacitySamples,
		store.AnalyticsReasonNoUseSamples, store.AnalyticsReasonZeroDenominator,
		store.AnalyticsReasonOutsideRetention, store.AnalyticsReasonBeforeFirstSample,
		store.AnalyticsReasonWorkerSamplesNotAttributable,
	}
	want := []string{
		"zero_duration_bucket", "zero_duration_range", "no_applicable_runs", "not_tracked",
		"gauge_unavailable", "vault_status_unavailable", "not_selected", "shared_quota_not_attributable",
		"no_samples", "no_capacity_samples", "no_use_samples", "zero_denominator",
		"outside_retention", "before_first_sample", "worker_samples_not_attributable",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reasons = %q, want %q", got, want)
	}
}

// Issue #4894: the recorded provider usage-limit history pairs. Each pair is kept textually
// identical except for the lines tagged owner-only (the user bound of the identity scan, and the
// owner's empty email) and all-only (the users join and the email it supplies). The tagged lines
// are pinned exactly, so a scope line cannot drift into the shared text.
func TestAnalyticsCapacityHeadroomStatementsDoNotDrift(t *testing.T) {
	blocks := capacitySQLBlocks(t)
	for _, c := range []struct {
		owner, all     string
		wantOwnerOnly  []string
		wantAllOnly    []string
		identityColumn string
	}{
		{
			owner: "AnalyticsOwnerAnthropicHeadroom", all: "AnalyticsAllAnthropicHeadroom",
			wantOwnerOnly: []string{
				"WHERE s.user_id = @user_id::uuid  -- owner-only",
				"AND s.user_id = @user_id::uuid  -- owner-only",
				"''::text AS email,  -- owner-only",
			},
			wantAllOnly: []string{
				"COALESCE(u.email, '')::text AS email,  -- all-only",
				"LEFT JOIN users u ON u.id = k.user_id  -- all-only",
			},
			identityColumn: "user_secret_id",
		},
		{
			owner: "AnalyticsOwnerCodexHeadroom", all: "AnalyticsAllCodexHeadroom",
			wantOwnerOnly: []string{
				"WHERE s.user_id = @user_id::uuid  -- owner-only",
				"AND s.user_id = @user_id::uuid  -- owner-only",
				"''::text AS email,  -- owner-only",
			},
			wantAllOnly: []string{
				"COALESCE(u.email, '')::text AS email,  -- all-only",
				"LEFT JOIN users u ON u.id = k.user_id  -- all-only",
			},
			identityColumn: "provider_account_id",
		},
	} {
		owner, all := blocks[c.owner], blocks[c.all]
		if owner == "" || all == "" {
			t.Fatalf("missing %s / %s statement block", c.owner, c.all)
		}
		if o, a := normalizeSlotsBlock(owner), normalizeSlotsBlock(all); o != a {
			ol, al := strings.Split(o, "\n"), strings.Split(a, "\n")
			for i := 0; i < len(ol) && i < len(al); i++ {
				if ol[i] != al[i] {
					t.Fatalf("%s / %s drifted at normalised line %d:\n owner: %s\n all:   %s", c.owner, c.all, i+1, ol[i], al[i])
				}
			}
			t.Fatalf("%s / %s drifted in length: %d vs %d lines", c.owner, c.all, len(ol), len(al))
		}
		if got := taggedLinesWith(owner, "-- owner-only"); !reflect.DeepEqual(got, c.wantOwnerOnly) {
			t.Errorf("%s owner-only lines (%d):\n got  %q\n want %q", c.owner, len(got), got, c.wantOwnerOnly)
		}
		if got := taggedLinesWith(owner, "-- all-only"); len(got) != 0 {
			t.Errorf("%s carries all-only lines: %q", c.owner, got)
		}
		if got := taggedLinesWith(all, "-- all-only"); !reflect.DeepEqual(got, c.wantAllOnly) {
			t.Errorf("%s all-only lines (%d):\n got  %q\n want %q", c.all, len(got), got, c.wantAllOnly)
		}
		if got := taggedLinesWith(all, "-- owner-only"); len(got) != 0 {
			t.Errorf("%s carries owner-only lines: %q", c.all, got)
		}
		if strings.Contains(all, "@user_id") {
			t.Errorf("%s filters on user_id", c.all)
		}
		// The owner key and the cap rules, in the shared text of both statements.
		for _, want := range []string{
			"WITH RECURSIVE",
			"(s.user_id, s." + c.identityColumn + ") > (p.user_id, p.ident)",
			"WHERE n.rn <= 201",
			"WHERE k.rn <= 200",
			"WHERE k.rn = 201",
			"s.bucket_start < (@bucket_ends::timestamptz[])[w.ord]",
			"LEAST(@outside_before::timestamptz, @now::timestamptz)",
		} {
			if !strings.Contains(owner, want) {
				t.Errorf("%s lacks %q", c.owner, want)
			}
		}
	}
}

// headroomArrayAggs returns the argument text of every array_agg( call of a statement, comments
// stripped, each with its balanced parentheses.
func headroomArrayAggs(sql string) []string {
	var lines []string
	for _, line := range strings.Split(sql, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		lines = append(lines, line)
	}
	text := strings.Join(lines, "\n")
	var out []string
	for rest := text; ; {
		i := strings.Index(rest, "array_agg(")
		if i < 0 {
			return out
		}
		rest = rest[i+len("array_agg("):]
		depth, end := 1, -1
		for j, r := range rest {
			if r == '(' {
				depth++
			} else if r == ')' {
				depth--
				if depth == 0 {
					end = j
					break
				}
			}
		}
		if end < 0 {
			return append(out, rest)
		}
		out = append(out, rest[:end])
		rest = rest[end:]
	}
}

// TestAnalyticsCapacityHeadroomArrayAggsAreOrdered: the parallel arrays of a headroom row are
// matched by position, so every array_agg( of the four statements must order by the same bucket
// ordinal (the alias arrays by the label order); an unordered array_agg would let two arrays of one
// row come out in different orders. Checked on the committed SQL file and on the generated text.
func TestAnalyticsCapacityHeadroomArrayAggsAreOrdered(t *testing.T) {
	const aliasOrder = "us.is_default DESC, lower(us.label), us.id"
	blocks := capacitySQLBlocks(t)
	generated := capacityStatements()
	for _, c := range []struct {
		name string
		want int // array_agg( calls: the per-bucket arrays, plus the two alias arrays of Codex
	}{
		{"AnalyticsOwnerAnthropicHeadroom", 6},
		{"AnalyticsAllAnthropicHeadroom", 6},
		{"AnalyticsOwnerCodexHeadroom", 7},
		{"AnalyticsAllCodexHeadroom", 7},
	} {
		for _, src := range []struct{ what, sql string }{{"SQL file", blocks[c.name]}, {"generated", generated[c.name]}} {
			aggs := headroomArrayAggs(src.sql)
			if len(aggs) != c.want {
				t.Errorf("%s (%s): %d array_agg( calls, want %d", c.name, src.what, len(aggs), c.want)
			}
			for _, agg := range aggs {
				parts := strings.Split(agg, " ORDER BY ")
				if len(parts) != 2 {
					t.Errorf("%s (%s): array_agg(%s) has no single ORDER BY", c.name, src.what, agg)
					continue
				}
				expr, order := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
				alias, _, _ := strings.Cut(expr, ".")
				want := alias + ".ord"
				if alias == "us" {
					want = aliasOrder
				}
				if order != want {
					t.Errorf("%s (%s): array_agg(%s) orders by %q, want %q", c.name, src.what, agg, order, want)
				}
			}
		}
	}
}
