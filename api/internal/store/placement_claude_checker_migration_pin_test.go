package store_test

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// PRD #4322 M2: the Claude checker placement migration. Like the Codex checker migration it composes
// on the placement function as the latest earlier migration left it, so a rebuilt Up cannot drop a
// predecessor clause and Down restores the predecessor exactly. Everything here is derived: the
// migration is found by its name suffix, and the predecessor is the Up definition of the
// highest-numbered earlier migration that defines the function (predecessorPlacementFunction), so a
// renumber on landing, or another placement migration landing first, does not break the pin.
//
// The migration deliberately leaves fn_run_env_effective_versions and fn_run_env_capability_ok to the
// user-scope migration that created them: its own Down drops them, and the placement function this
// Down restores still calls them.
const (
	// placementClaudeCheckerClause is the one clause the Up adds, directly after the judge clause of
	// the Claude provider arm (the leading space belongs to the clause, so removing it once restores
	// the predecessor byte for byte).
	placementClaudeCheckerClause = " AND (r.kind <> 'cross_check' OR 'claude_provider_checker_v1' = ANY(w.protocol_capabilities))"
	// placementClaudeArmWithChecker is the whole Claude provider arm as the Up writes it.
	placementClaudeArmWithChecker = "(r.harness = 'claude' AND 'claude_provider_v1' = ANY(w.protocol_capabilities) AND (r.kind <> 'judge' OR 'claude_provider_judge_v1' = ANY(w.protocol_capabilities))" + placementClaudeCheckerClause + ")"
)

// claudeCheckerMigrationAndPredecessor returns the one *_placement_claude_provider_checker_capability.sql
// migration and the Up definition of fn_placement_admitting_workers it replaces.
func claudeCheckerMigrationAndPredecessor(t *testing.T) (migration, prior, priorFile string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("migrations", "*_placement_claude_provider_checker_capability.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("want exactly one migrations/*_placement_claude_provider_checker_capability.sql, got %v", matches)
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

// Down restores the predecessor's Up function exactly (CREATE OR REPLACE, header and every clause) and
// drops nothing: the run_env helper functions belong to the predecessor chain.
func TestPlacementClaudeCheckerDownRestoresPredecessorFunction(t *testing.T) {
	migration, prior, priorFile := claudeCheckerMigrationAndPredecessor(t)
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
	if strings.Contains(down, "claude_provider_checker_v1") {
		t.Fatalf("%s Down still carries the Claude checker clause", migration)
	}
	drop := regexp.MustCompile(`(?i)\bDROP\s+FUNCTION\b`)
	if drop.MatchString(downSection) {
		t.Fatalf("%s Down drops a function: fn_run_env_capability_ok and fn_run_env_effective_versions belong to the user-scope migration, whose own Down drops them", migration)
	}
	upSection, _ := migrationSection(t, migration, false)
	if drop.MatchString(upSection) {
		t.Fatalf("%s Up drops a function", migration)
	}
	// The placement function is the one function the migration touches, and a lock timeout bounds its
	// DDL as in the Codex checker migration.
	for _, section := range []struct{ name, text string }{{"Up", upSection}, {"Down", downSection}} {
		if !strings.Contains(section.text, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s %s lacks SET LOCAL lock_timeout = '5s'", migration, section.name)
		}
		if n := len(regexp.MustCompile(`(?i)\bCREATE\s+(OR\s+REPLACE\s+)?FUNCTION\b`).FindAllString(section.text, -1)); n != 1 {
			t.Errorf("%s %s defines %d functions, want exactly the placement function", migration, section.name, n)
		}
	}
}

// Up is the predecessor's Up function plus exactly the Claude checker clause: removing the clause once
// gives the predecessor from the FUNCTION keyword on (so the header, every comment inside the body and
// every other clause are byte-identical, and the Up adds no comment inside the function body), the
// clause occurs once, and it sits inside the Claude provider arm right after its judge clause.
func TestPlacementClaudeCheckerUpAddsOnlyTheCheckerClause(t *testing.T) {
	migration, prior, priorFile := claudeCheckerMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	up := functionBlock(t, migration, upSection, placementFunction)
	if up == "" {
		t.Fatalf("%s Up does not define %s", migration, placementFunction)
	}
	if !regexp.MustCompile(`(?is)^CREATE\s+OR\s+REPLACE\s+FUNCTION\b`).MatchString(up) {
		t.Fatalf("%s Up must redefine %s with CREATE OR REPLACE FUNCTION", migration, placementFunction)
	}
	if got := strings.Count(up, "claude_provider_checker_v1"); got != 1 {
		t.Fatalf("%s Up mentions claude_provider_checker_v1 %d times, want 1", migration, got)
	}
	if got := strings.Count(up, placementClaudeCheckerClause); got != 1 {
		t.Fatalf("%s Up carries the Claude checker clause %d times, want 1", migration, got)
	}
	if got := strings.Count(up, placementClaudeArmWithChecker); got != 1 {
		t.Fatalf("%s Up carries the Claude provider arm with the checker clause %d times, want 1 (the clause must sit inside the Claude arm, right after its judge clause)", migration, got)
	}
	// The clause precedes the Codex arm, so it cannot be inside (or after) it.
	if clause, codexArm := strings.Index(up, placementClaudeCheckerClause), strings.Index(up, "OR (r.harness = 'codex'"); clause < 0 || codexArm < 0 || clause > codexArm {
		t.Fatalf("%s Up places the Claude checker clause at %d, not before the Codex arm at %d", migration, clause, codexArm)
	}
	stripped := strings.Replace(up, placementClaudeCheckerClause, "", 1)
	if got, want := fromFunctionKeyword(stripped), fromFunctionKeyword(prior); got != want {
		t.Fatalf("%s Up minus the Claude checker clause (%d bytes) differs from %s Up function (%d bytes)", migration, len(got), priorFile, len(want))
	}
}

// The header comment keeps the rollback advice the user-scope migration established: the new queries
// require the capability, so the app is rolled back before Down.
func TestPlacementClaudeCheckerMigrationNamesItsRollbackOrder(t *testing.T) {
	migration, _, _ := claudeCheckerMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	if !strings.Contains(upSection, "roll the app back BEFORE running Down") {
		t.Fatalf("%s header lacks the rollback order (roll the app back BEFORE running Down)", migration)
	}
}
