package store

import (
	"strings"
	"testing"
)

// PRD #4848: the Slack App Home reads the owner's open decisions through ListRunsForUserByIDs and
// converts each row with ListRunsForUserRow(row), so the handler's list decoration code serves the
// Home unchanged. The conversion below stops compiling the moment the two generated rows differ
// in a field or a type (Go ignores struct tags in a conversion, so a tag alone would not stop it);
// the SELECT-text test below pins the column aliases, from which sqlc derives the field names and
// tags, and catches the drift that leaves the field set alone (a column expression edited in one
// query only).
var _ = ListRunsForUserRow(ListRunsForUserByIDsRow{})

// The kind filter the Runs page applies (runkind.Listed mirrors it): meta-runs and checker or eval
// children are never shown, so no Slack surface may show them either.
const slackHomeListedKindsFilter = "r.kind NOT IN ('chat', 'judge', 'cross_check', 'eval_trial', 'eval_grade', 'eval_holdout')"

// selectThroughJoins is the text of a ListRunsForUser-shaped query from its SELECT list through the
// last JOIN, i.e. everything before the main WHERE. sqlc renders the parameters positionally, and the
// only parameter ahead of the WHERE is @background_grace_cutoff ($1) in both queries.
func selectThroughJoins(t *testing.T, name, sql string) string {
	t.Helper()
	start := strings.Index(sql, "\nSELECT ")
	end := strings.Index(sql, "\nWHERE r.user_id = ")
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("%s: cannot locate the SELECT list (at %d) and the main WHERE (at %d) in the generated query", name, start, end)
	}
	return sql[start:end]
}

func TestListRunsForUserByIDsSelectMatchesListRunsForUser(t *testing.T) {
	want := selectThroughJoins(t, "ListRunsForUser", listRunsForUser)
	got := selectThroughJoins(t, "ListRunsForUserByIDs", listRunsForUserByIDs)

	// Vacuity guard: an identical pair of truncated or empty slices must not pass.
	for _, marker := range []string{
		"fn_run_priority_class(r.kind, r.priority, r.created_at < $1)",
		"AS has_available_capture",
		"AS has_live_plan_cross_check",
		"AS has_live_code_cross_check",
		"LEFT JOIN run_reviews rv",
		"AND rv.user_id = r.user_id",
	} {
		if !strings.Contains(want, marker) {
			t.Fatalf("ListRunsForUser's SELECT list no longer contains %q: update this test's markers", marker)
		}
	}

	if got != want {
		t.Errorf("ListRunsForUserByIDs's SELECT list / FROM / JOINs differ from ListRunsForUser's; they must stay byte-identical\nfirst difference at byte %d", firstDifference(got, want))
	}
}

func firstDifference(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// The Home links only into its own owner's live threads. The LiveDB test
// (TestListSlackHomeAnchorsLiveDB) proves the behaviour; this pins the two predicates in the default
// gate, which skips LiveDB tests.
func TestListSlackHomeAnchorsKeepsItsOwnerAndLiveFilters(t *testing.T) {
	for _, want := range []string{
		"JOIN runs r ON r.id = m.run_id",
		"WHERE r.user_id = $1",
		"AND m.run_id = ANY($2::uuid[])",
		"AND m.delivery_invalidated_at IS NULL",
		"ORDER BY m.run_id",
	} {
		if !strings.Contains(listSlackHomeAnchors, want) {
			t.Errorf("ListSlackHomeAnchors lost %q", want)
		}
	}
}

func TestOpenDecisionQueriesCarryTheListedKindFilter(t *testing.T) {
	for name, sql := range map[string]string{
		"ListRunsForUser":               listRunsForUser,
		"ListRunsForUserByIDs":          listRunsForUserByIDs,
		"ListOpenDecisionRunIDsForUser": listOpenDecisionRunIDsForUser,
	} {
		if !strings.Contains(sql, slackHomeListedKindsFilter) {
			t.Errorf("%s lost the listed-kinds filter %q", name, slackHomeListedKindsFilter)
		}
	}
	for name, sql := range map[string]string{
		"ListRunsForUserByIDs":          listRunsForUserByIDs,
		"ListOpenDecisionRunIDsForUser": listOpenDecisionRunIDsForUser,
	} {
		if !strings.Contains(sql, "WHERE r.user_id = ") {
			t.Errorf("%s lost its owner scope", name)
		}
	}
}
