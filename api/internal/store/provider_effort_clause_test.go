package store_test

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Issue #5115 D5: a provider-bound run whose pinned revision's model_map carries a per-model effort key needs
// a worker advertising provider_model_effort_v1, at every claim, placement, count, wake and reap site. The
// term is always a SEPARATE conjunct from the engine provider arms. These pins need no database; they read
// the generated *.sql.go constants (what executes) and the query files. The capability's SQL/Go agreement
// and the claim behaviour are the LiveDB tests beside this file.

// effortClauseQueries is the census of named queries that call the helper and how many times each does
// (comment lines excluded). The queries that only call fn_placement_admitting_workers (the unplaceable-run
// trigger's generic arm, the wake-demand non-chat arm, the wake-suppression check) get the term through the
// function, pinned in TestPlacementAdmittingWorkersCarriesEveryInlineClause and
// placement_provider_effort_migration_pin_test.go.
var effortClauseQueries = map[string]int{
	"ClaimRun":                              2, // the claimant and the fleet-spread peer
	"ClaimChatRun":                          1,
	"CountOnlineWorkersClaimableForRun":     1,
	"CountOnlineWorkersSatisfyingProvider":  1,
	"ListUnplaceableQueuedRunsForEphemeral": 1, // the job arm; every other kind goes through the placement function
	"ListSaturationQueuedRunsForEphemeral":  2,
	"ListStaleHibernationWakes":             1,
	"HibernationWakeProvenanceAdmits":       1, // the recheck the wake callers run under the locks
	"ListHibernationWakeDemand":             1, // the chat arm; every other kind goes through the placement function
	"LockUnservableEphemeralJobWorkers":     1,
	"LockReapableEphemeralWorkers":          1,
	"DeleteLockedEphemeralWorkers":          1,
	"CreateCodeCrossCheckChild":             1,
}

// effortNotApplicable lists the queries that name a provider capability but deliberately carry no effort term,
// each with the reason; the reverse scan skips them.
var effortNotApplicable = map[string]string{
	// The job-runner health count only answers "is there a non-Docker job runner (with the provider job
	// capabilities for a provider-bound job)"; the effort question for a provider-bound job is asked first, by
	// CountOnlineWorkersSatisfyingProvider, which carries the term.
	"CountOnlineWorkersSatisfyingJobRunner": "the provider rung asks the effort question before the job-runner rung",
}

// TestProviderEffortClauseSitesPinned pins the per-query count of the helper call and, in reverse, that no
// query names an engine provider capability (the claim-predicate marker) without it: a new consumer of the
// provider claim predicate that forgets the effort term would hand an effort-bearing run to a worker that
// drops the effort key. A query that only calls the placement function does not name those capabilities, so it
// is not caught here, by design. Frozen legacy copies (store/testdata, fresh_resume_base_text_test.go) are not
// live queries and are not scanned.
func TestProviderEffortClauseSitesPinned(t *testing.T) {
	bodies := namedQueryBodies(t)
	for name, want := range effortClauseQueries {
		body, ok := bodies[name]
		if !ok {
			t.Errorf("%s: named query not found", name)
			continue
		}
		if got := strings.Count(body, providerEffortHelper+"("); got != want {
			t.Errorf("%s calls %s %d times, want %d", name, providerEffortHelper, got, want)
		}
	}
	names := make([]string, 0, len(bodies))
	for name := range bodies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		body := bodies[name]
		if _, pinned := effortClauseQueries[name]; !pinned && strings.Contains(body, providerEffortHelper) {
			t.Errorf("%s calls %s but is not a pinned site", name, providerEffortHelper)
		}
		if _, exempt := effortNotApplicable[name]; exempt {
			continue
		}
		for _, marker := range []string{"'claude_provider_v1'", "'codex_provider_v1'", "'claude_provider_job_v1'"} {
			if strings.Contains(body, marker) && !strings.Contains(body, providerEffortHelper) {
				t.Errorf("%s names %s without %s: a provider claim predicate must carry the per-model effort term", name, marker, providerEffortHelper)
			}
		}
	}
}

// TestProviderEffortClauseExactOperandForms pins the exact text of the term in every alias form the sites use:
// the run's own alias, the capability operand of the worker the site tests (the claimant parameter, the peer,
// the worker row), and the null guard that keeps an unbound run from reaching the lookup.
func TestProviderEffortClauseExactOperandForms(t *testing.T) {
	guarded := func(run, caps string) string {
		return "AND (" + run + ".model_provider_key_mode IS NULL OR " + providerEffortHelper + "(" + caps + ", " + run + ".model_provider_id, " + run + ".model_provider_revision))"
	}

	// ClaimRun's claimant arm: the worker capability array is the numbered parameter its engine arms use.
	claim := generatedQuerySQL(t, "runtime.sql.go", "claimRun")
	claimRe := regexp.MustCompile(`'claude_provider_v1' = ANY\((\$\d+::text\[\])\)`)
	claimCaps := claimRe.FindStringSubmatch(claim)
	if claimCaps == nil {
		t.Fatal("ClaimRun: the claimant's capability parameter was not found")
	}
	for _, tc := range []struct {
		name, file, constName, form string
		want                        int
	}{
		{"ClaimRun claimant", "runtime.sql.go", "claimRun", guarded("r", claimCaps[1]), 1},
		{"ClaimRun peer", "runtime.sql.go", "claimRun", guarded("r", "p.protocol_capabilities"), 1},
		{"ClaimChatRun", "chat.sql.go", "claimChatRun", guarded("r", chatCapsParam(t)), 1},
		{"CountOnlineWorkersClaimableForRun", "runtime.sql.go", "countOnlineWorkersClaimableForRun", guarded("run", "w.protocol_capabilities"), 1},
		{"ListSaturationQueuedRunsForEphemeral", "runtime.sql.go", "listSaturationQueuedRunsForEphemeral", guarded("r", "w.protocol_capabilities"), 2},
		// The job arm of the unplaceable-run trigger sits inside NOT EXISTS (workers wj ...): the positive form
		// makes a worker without the capability a non-satisfier, so the job stays demand.
		{"ListUnplaceableQueuedRunsForEphemeral", "runtime.sql.go", "listUnplaceableQueuedRunsForEphemeral", guarded("r", "wj.protocol_capabilities"), 1},
		{"ListHibernationWakeDemand", "hibernation.sql.go", "listHibernationWakeDemand", guarded("r", "w.protocol_capabilities"), 1},
		{"LockUnservableEphemeralJobWorkers", "jobs.sql.go", "lockUnservableEphemeralJobWorkers", guarded("r", "w.protocol_capabilities"), 1},
	} {
		sql := generatedQuerySQL(t, tc.file, tc.constName)
		if got := strings.Count(sql, tc.form); got != tc.want {
			t.Errorf("%s carries the effort-term form %q %d times, want %d", tc.name, tc.form, got, tc.want)
		}
	}

	// The job-sweep site is a NEGATED group (a worker that does not satisfy ... is unservable): the term must
	// sit inside that NOT group, with the other capability terms, not after it.
	sweep := generatedQuerySQL(t, "jobs.sql.go", "lockUnservableEphemeralJobWorkers")
	notGroup := strings.Index(sweep, "AND NOT (NOT COALESCE(w.docker_enabled, false)")
	term := strings.Index(sweep, providerEffortHelper)
	neverRegistered := strings.Index(sweep, "OR (w.last_heartbeat_at IS NULL AND w.created_at <")
	if notGroup < 0 || term < notGroup || neverRegistered < term {
		t.Errorf("LockUnservableEphemeralJobWorkers: the effort term (at %d) is not inside the NOT group (%d..%d)", term, notGroup, neverRegistered)
	}

	// The stale-wake release is its own top-level disjunct after the negated CASE, guarded on the run's
	// provider id (a stale row is released when the helper does NOT admit).
	stale := generatedQuerySQL(t, "hibernation.sql.go", "listStaleHibernationWakes")
	staleTerm := "OR (r.model_provider_id IS NOT NULL AND " + providerEffortHelper + "(w.protocol_capabilities, r.model_provider_id, r.model_provider_revision) IS NOT TRUE)"
	caseEnd, termAt, orderAt := strings.Index(stale, "ELSE false END)"), strings.Index(stale, staleTerm), strings.Index(stale, "ORDER BY hw.worker_id, hw.run_id")
	if strings.Count(stale, staleTerm) != 1 || caseEnd < 0 || termAt < caseEnd || orderAt < termAt {
		t.Errorf("ListStaleHibernationWakes must carry %q exactly once between the negated provider CASE (%d) and its ORDER BY (%d), found at %d", staleTerm, caseEnd, orderAt, termAt)
	}

	// The provider-bound health count has no run row: the provider id and revision are its two trailing
	// parameters (asserted against the generated call below), guarded on the id so the ordinary question
	// (id unset) adds nothing.
	count := generatedQuerySQL(t, "runtime.sql.go", "countOnlineWorkersSatisfyingProvider")
	if form := "AND ($6::uuid IS NULL OR " + providerEffortHelper + "(w.protocol_capabilities, $6::uuid, $7::int))"; strings.Count(count, form) != 1 {
		t.Errorf("CountOnlineWorkersSatisfyingProvider lacks %q", form)
	}
	if call := generatedCallArgs(t, "runtime.sql.go", "countOnlineWorkersSatisfyingProvider"); !strings.HasSuffix(call, "arg.EvalGradeRunID, arg.ModelProviderID, arg.ModelProviderRevision,") {
		t.Errorf("CountOnlineWorkersSatisfyingProvider's trailing arguments are not the provider id and revision: %s", call)
	}

	// CreateCodeCrossCheckChild: the term tests the same two parameters the child's provider columns are
	// stamped from, guarded on the id.
	child := generatedQuerySQL(t, "code_cross_check.sql.go", "createCodeCrossCheckChild")
	stamp := regexp.MustCompile(`(\$\d+)::uuid, (\$\d+)::int, \$\d+::text, \$\d+::uuid, \$\d+::bigint FROM runs lead`).FindStringSubmatch(child)
	if stamp == nil {
		t.Fatal("CreateCodeCrossCheckChild: the provider stamp parameters were not found")
	}
	childForm := "AND (" + stamp[1] + "::uuid IS NULL OR " + providerEffortHelper + "(w.protocol_capabilities, " + stamp[1] + "::uuid, " + stamp[2] + "::int))"
	if got := strings.Count(child, childForm); got != 1 {
		t.Errorf("CreateCodeCrossCheckChild carries %q %d times, want 1", childForm, got)
	}
}

// chatCapsParam is the numbered parameter ClaimChatRun's claude_provider_v1 clause tests.
func chatCapsParam(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`'claude_provider_v1' = ANY\((\$\d+::text\[\])\)`).FindStringSubmatch(generatedQuerySQL(t, "chat.sql.go", "claimChatRun"))
	if m == nil {
		t.Fatal("ClaimChatRun: the capability parameter was not found")
	}
	return m[1]
}

// generatedCallArgs returns the comma-joined argument list after the constant in the generated call of a
// query method, so the order of the trailing arguments is asserted against the numbered placeholders.
func generatedCallArgs(t *testing.T, file, constName string) string {
	t.Helper()
	rawBytes, err := os.ReadFile(file) //nolint:gosec // G304: a fixed generated-file name in this package directory, read-only.
	if err != nil {
		t.Fatal(err)
	}
	raw := string(rawBytes)
	re := regexp.MustCompile(`(?s)\(ctx,\s*` + constName + `,\s*(.*?)\s*\)\n`)
	m := re.FindStringSubmatch(raw)
	if m == nil {
		t.Fatalf("call of %s not found in %s", constName, file)
	}
	return strings.Join(strings.Fields(strings.ReplaceAll(m[1], "\n", " ")), " ")
}

// The two reap queries (the candidate lock and the delete that re-checks it) must carry the identical effort
// term, or a worker the lock selects survives the delete (or the reverse): the reaper would churn a worker
// forever. Compared as the whole provider disjunct, whitespace-collapsed.
func TestReapCopiesCarryTheIdenticalEffortTerm(t *testing.T) {
	disjunct := func(file, constName string) string {
		sql := generatedQuerySQL(t, file, constName)
		start := strings.Index(sql, "AND r.model_provider_key_mode IS NOT NULL AND (NOT (")
		end := strings.Index(sql[max(start, 0):], "AND r.status NOT IN ('completed', 'failed', 'cancelled')")
		if start < 0 || end < 0 {
			t.Fatalf("%s: the provider reap disjunct was not found", constName)
		}
		return sql[start : start+end]
	}
	lock := disjunct("hosted_workers.sql.go", "lockReapableEphemeralWorkers")
	del := disjunct("hosted_workers.sql.go", "deleteLockedEphemeralWorkers")
	if lock != del {
		t.Fatalf("the reap copies differ:\nlock:   %s\ndelete: %s", lock, del)
	}
	want := "OR (r.model_provider_id IS NOT NULL AND " + providerEffortHelper + "(w.protocol_capabilities, r.model_provider_id, r.model_provider_revision) IS NOT TRUE))"
	if !strings.HasSuffix(strings.TrimSpace(lock), want) {
		t.Fatalf("the reap disjunct does not end with the effort term %q:\n%s", want, lock)
	}
	if got := strings.Count(lock, providerEffortHelper); got != 1 {
		t.Fatalf("the reap disjunct calls the helper %d times, want 1", got)
	}
}
