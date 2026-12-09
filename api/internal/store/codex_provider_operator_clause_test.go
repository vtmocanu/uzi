package store_test

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// PRD #5028 D4: a Codex run bound to an organization-funded provider (model_provider_key_mode =
// 'operator_key') needs codex_provider_operator_v1 on top of its Codex provider capabilities, at every
// claim, placement, count, wake and reap site. The term is written inside each site's existing Codex
// provider arm and is mode-conditional, so a Codex user_key run and every Claude run keep today's
// predicate. These pins need no database; they read the generated *.sql.go constants (what executes) and
// the query files.

// operatorClauseQueries is the census of named queries that carry the operator term and how many times
// each names the capability (comment lines excluded). fn_placement_admitting_workers carries its own copy
// in the placement migration (placement_codex_operator_migration_pin_test.go); the queries that only call
// that function (hibernation demand, the unplaceable-run trigger) get the term through it.
var operatorClauseQueries = map[string]int{
	"ClaimRun":                             2, // the claimant and the fleet-spread peer
	"CountOnlineWorkersClaimableForRun":    1,
	"CountOnlineWorkersSatisfyingProvider": 1,
	"ListSaturationQueuedRunsForEphemeral": 2,
	"ListStaleHibernationWakes":            1,
	"LockReapableEphemeralWorkers":         1,
	"DeleteLockedEphemeralWorkers":         1,
	"CreateCodeCrossCheckChild":            1,
}

// TestCodexProviderOperatorClauseSitesPinned pins the per-query count of the capability and, in reverse,
// that no query names codex_provider_v1 without it: a new consumer of the Codex provider claim predicate
// that forgets the mode term would hand an organization key to a worker without the provider-key
// screening. Frozen legacy copies (store/testdata, fresh_resume_base_text_test.go) are not live queries
// and are not scanned.
func TestCodexProviderOperatorClauseSitesPinned(t *testing.T) {
	const operator, provider = "'codex_provider_operator_v1'", "'codex_provider_v1'"
	bodies := namedQueryBodies(t)
	for name, want := range operatorClauseQueries {
		body, ok := bodies[name]
		if !ok {
			t.Errorf("%s: named query not found", name)
			continue
		}
		if got := strings.Count(body, operator); got != want {
			t.Errorf("%s names codex_provider_operator_v1 %d times, want %d", name, got, want)
		}
	}
	names := make([]string, 0, len(bodies))
	for name := range bodies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		body := bodies[name]
		if _, pinned := operatorClauseQueries[name]; !pinned && strings.Contains(body, operator) {
			t.Errorf("%s names codex_provider_operator_v1 but is not a pinned site", name)
		}
		if strings.Contains(body, provider) && !strings.Contains(body, operator) {
			t.Errorf("%s names codex_provider_v1 without codex_provider_operator_v1: a Codex provider claim predicate must carry the organization-funded term", name)
		}
	}
}

// generatedQuerySQL returns one generated query constant's SQL from a *.sql.go file, whitespace-collapsed,
// so a multi-line arm is compared by its tokens.
func generatedQuerySQL(t *testing.T, file, constName string) string {
	t.Helper()
	raw, err := os.ReadFile(file) //nolint:gosec // G304: a fixed generated-file name in this package directory, read-only.
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "const "+constName+" = `-- name: ")
	if start < 0 {
		t.Fatalf("generated constant %s not found in %s", constName, file)
	}
	body := src[start+len("const "+constName+" = `"):]
	end := strings.Index(body, "\n`")
	if end < 0 {
		t.Fatalf("generated constant %s is unterminated", constName)
	}
	return strings.Join(strings.Fields(body[:end]), " ")
}

// TestCodexProviderOperatorClauseExactOperandForms pins the exact text of the term in every alias form the
// sites use: it sits directly after the Codex checker clause, inside the Codex provider arm, over the
// same capability operand as the arm's other clauses, and tests the run row's own mode column (or the
// statement's mode parameter where there is no run row).
func TestCodexProviderOperatorClauseExactOperandForms(t *testing.T) {
	// term renders the operator term for one run alias and capability operand.
	term := func(modeExpr, caps string) string {
		return "AND (" + modeExpr + " IS DISTINCT FROM 'operator_key' OR 'codex_provider_operator_v1' = ANY(" + caps + "))"
	}
	checker := func(kind, caps string) string {
		return "(" + kind + " <> 'cross_check' OR 'codex_provider_checker_v1' = ANY(" + caps + "))"
	}

	// ClaimRun's claimant arm: the worker capability array is a numbered parameter, the same one in all
	// four operands.
	claimRe := regexp.MustCompile(`'codex_provider_checker_v1' = ANY\((\$\d+::text\[\])\)\) AND \(r\.model_provider_key_mode IS DISTINCT FROM 'operator_key' OR 'codex_provider_operator_v1' = ANY\((\$\d+::text\[\])\)\)\)\)`)
	claim := generatedQuerySQL(t, "runtime.sql.go", "claimRun")
	if m := claimRe.FindStringSubmatch(claim); m == nil || m[1] != m[2] {
		t.Errorf("ClaimRun claimant arm lacks the operator term directly after the checker clause over one parameter: %v", m)
	}

	for _, tc := range []struct {
		name, file, constName, form string
		want                        int
	}{
		// ClaimRun's peer arm (fleet-spread deferral): the peer's capability column.
		{"ClaimRun peer arm", "runtime.sql.go", "claimRun", checker("r.kind", "p.protocol_capabilities") + " " + term("r.model_provider_key_mode", "p.protocol_capabilities") + "))", 1},
		// The worker count mirrors the claim under the `run` alias.
		{"CountOnlineWorkersClaimableForRun", "runtime.sql.go", "countOnlineWorkersClaimableForRun", checker("run.kind", "w.protocol_capabilities") + " " + term("run.model_provider_key_mode", "w.protocol_capabilities") + "))", 1},
		{"ListSaturationQueuedRunsForEphemeral", "runtime.sql.go", "listSaturationQueuedRunsForEphemeral", checker("r.kind", "w.protocol_capabilities") + " " + term("r.model_provider_key_mode", "w.protocol_capabilities") + "))", 2},
		// The reap predicate sits inside NOT (...): an operator Codex run on an old worker is reaped.
		{"LockReapableEphemeralWorkers", "hosted_workers.sql.go", "lockReapableEphemeralWorkers", checker("r.kind", "w.protocol_capabilities") + " " + term("r.model_provider_key_mode", "w.protocol_capabilities") + "))", 1},
		{"DeleteLockedEphemeralWorkers", "hosted_workers.sql.go", "deleteLockedEphemeralWorkers", checker("r.kind", "w.protocol_capabilities") + " " + term("r.model_provider_key_mode", "w.protocol_capabilities") + "))", 1},
		// The stale-wake release is the negated CASE: the arm has no closing parenthesis of its own.
		{"ListStaleHibernationWakes", "hibernation.sql.go", "listStaleHibernationWakes", checker("r.kind", "w.protocol_capabilities") + " " + term("r.model_provider_key_mode", "w.protocol_capabilities") + " ELSE false END)", 1},
		// The provider-bound health count has no run row: the mode is the statement's own parameter ($4 after
		// user, engine and kind; asserted against the generated call below).
		{"CountOnlineWorkersSatisfyingProvider", "runtime.sql.go", "countOnlineWorkersSatisfyingProvider", "AND ($3::text <> 'cross_check' OR 'codex_provider_checker_v1' = ANY(w.protocol_capabilities)) " + term("$4::text", "w.protocol_capabilities") + ")", 1},
	} {
		sql := generatedQuerySQL(t, tc.file, tc.constName)
		if got := strings.Count(sql, tc.form); got != tc.want {
			t.Errorf("%s carries the operator-term form %q %d times, want %d", tc.name, tc.form, got, tc.want)
		}
	}

	// $4 is the mode parameter of the health count: it is the fourth argument the generated call passes.
	raw, err := os.ReadFile("runtime.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	callRe := regexp.MustCompile(`countOnlineWorkersSatisfyingProvider,\s+arg\.UserID,\s+arg\.Engine,\s+arg\.Kind,\s+arg\.ModelProviderKeyMode,\s+arg\.EvalGradeRunID,`)
	if !callRe.Match(raw) {
		t.Error("CountOnlineWorkersSatisfyingProvider's fourth argument is not ModelProviderKeyMode: the $4 operator term would test another value")
	}

	// CreateCodeCrossCheckChild: the operator term tests the same parameter the child's mode column is
	// stamped from, and sits inside the CASE's Codex arm, before the Claude arm.
	child := generatedQuerySQL(t, "code_cross_check.sql.go", "createCodeCrossCheckChild")
	stampRe := regexp.MustCompile(`\$\d+::uuid, \$\d+::int, (\$\d+::text), \$\d+::uuid, \$\d+::bigint FROM runs lead`)
	stamp := stampRe.FindStringSubmatch(child)
	if stamp == nil {
		t.Fatal("CreateCodeCrossCheckChild: the model_provider_key_mode stamp parameter was not found")
	}
	wantArm := "AND 'codex_provider_checker_v1' = ANY(w.protocol_capabilities) " + term(stamp[1], "w.protocol_capabilities") + ") WHEN 'claude' THEN"
	if got := strings.Count(child, wantArm); got != 1 {
		t.Errorf("CreateCodeCrossCheckChild carries %q %d times, want 1", wantArm, got)
	}
}
