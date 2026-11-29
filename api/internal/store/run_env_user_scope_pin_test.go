package store_test

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// userScopeMigrationAndPredecessor returns the one *_run_env_user_scope.sql migration (PRD #4416
// M4) and the Up definition of fn_placement_admitting_workers it replaces: the one in the
// highest-numbered earlier migration that defines it, derived rather than named so a renumber on
// landing does not break the pin.
func userScopeMigrationAndPredecessor(t *testing.T) (migration, prior, priorFile string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("migrations", "*_run_env_user_scope.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("want exactly one migrations/*_run_env_user_scope.sql, got %v", matches)
	}
	migration = filepath.Base(matches[0])
	all, err := filepath.Glob(filepath.Join("migrations", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	var earlier []string
	for _, m := range all {
		if base := filepath.Base(m); base < migration {
			earlier = append(earlier, base)
		}
	}
	sort.Strings(earlier)
	prior, priorFile = predecessorPlacementFunction(t, migration, earlier)
	return migration, prior, priorFile
}

// The user-scope migration's Down restores fn_placement_admitting_workers exactly as the latest
// earlier migration left it, and only then drops the two helper functions its call-site clause
// uses, in dependency order (capability_ok calls effective_versions).
func TestRunEnvUserScopeDownRestoresPredecessorFunction(t *testing.T) {
	migration, prior, priorFile := userScopeMigrationAndPredecessor(t)
	t.Logf("%s Down is compared with the Up of %s", migration, priorFile)
	downSection, found := migrationSection(t, migration, true)
	if !found {
		t.Fatalf("%s has no Down section", migration)
	}
	down := functionBlock(t, migration, downSection, placementFunction)
	if down == "" {
		t.Fatalf("%s Down does not define %s", migration, placementFunction)
	}
	if !regexp.MustCompile(`(?is)^CREATE\s+OR\s+REPLACE\s+FUNCTION\b`).MatchString(down) {
		t.Fatalf("%s Down must redefine %s with CREATE OR REPLACE FUNCTION", migration, placementFunction)
	}
	if fromFunctionKeyword(down) != fromFunctionKeyword(prior) {
		t.Fatalf("%s Down function (%d bytes) differs from %s Up function (%d bytes)", migration, len(down), priorFile, len(prior))
	}
	restore := strings.Index(downSection, down)
	dropOK := strings.Index(downSection, "DROP FUNCTION fn_run_env_capability_ok(")
	dropEff := strings.Index(downSection, "DROP FUNCTION fn_run_env_effective_versions(")
	if restore < 0 || dropOK < restore || dropEff < dropOK {
		t.Fatalf("%s Down must restore the placement function, then drop fn_run_env_capability_ok, then fn_run_env_effective_versions", migration)
	}
}

// The Up function is the predecessor's Up function with exactly the run_env claim clause (its
// comment lines and its one AND line) replaced, so a rebuilt Up cannot drop a predecessor clause.
// Removing the clause block from both leaves the same text.
func TestRunEnvUserScopeUpChangesOnlyRunEnvClause(t *testing.T) {
	migration, prior, priorFile := userScopeMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	up := functionBlock(t, migration, upSection, placementFunction)
	if up == "" {
		t.Fatalf("%s Up does not define %s", migration, placementFunction)
	}
	strip := func(block, clausePrefix string) string {
		var out []string
		removed := 0
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), clausePrefix) {
				removed++
				for len(out) > 0 && strings.HasPrefix(strings.TrimSpace(out[len(out)-1]), "--") {
					out = out[:len(out)-1]
				}
				continue
			}
			out = append(out, line)
		}
		if removed != 1 {
			t.Fatalf("want exactly one %q clause, found %d", clausePrefix, removed)
		}
		return fromFunctionKeyword(strings.Join(out, "\n"))
	}
	if got, want := strip(up, "AND ('run_env_v2' = ANY("), strip(prior, "AND ('run_env_v1' = ANY("); got != want {
		t.Fatalf("%s Up minus the run_env clause (%d bytes) differs from %s Up minus its run_env clause (%d bytes)", migration, len(got), priorFile, len(want))
	}
}
