package store_test

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// PRD #5028 D4: the Codex organization-funded placement migration. Like the Claude checker migration it
// composes on the placement function as the latest earlier migration left it, so a rebuilt Up cannot drop
// a predecessor clause and Down restores the predecessor exactly. Everything here is derived: the
// migration is found by its name suffix, and the predecessor is the Up definition of the highest-numbered
// earlier migration that defines the function (predecessorPlacementFunction), so a renumber on landing, or
// another placement migration landing first, does not break the pin.
const (
	// placementCodexOperatorClause is the one clause the Up adds, directly after the checker clause of the
	// Codex provider arm and inside that arm (the leading space belongs to the clause, so removing it once
	// restores the predecessor byte for byte).
	placementCodexOperatorClause = " AND (r.model_provider_key_mode IS DISTINCT FROM 'operator_key' OR 'codex_provider_operator_v1' = ANY(w.protocol_capabilities))"
	// placementCodexArmWithOperator is the whole Codex provider arm as the Up writes it.
	placementCodexArmWithOperator = "(r.harness = 'codex' AND 'codex_provider_v1' = ANY(w.protocol_capabilities) AND (r.kind <> 'judge' OR 'codex_provider_judge_v1' = ANY(w.protocol_capabilities)) AND (r.kind <> 'cross_check' OR 'codex_provider_checker_v1' = ANY(w.protocol_capabilities))" + placementCodexOperatorClause + ")"
)

// codexOperatorMigrationAndPredecessor returns the one *_placement_codex_provider_operator_capability.sql
// migration and the Up definition of fn_placement_admitting_workers it replaces.
func codexOperatorMigrationAndPredecessor(t *testing.T) (migration, prior, priorFile string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("migrations", "*_placement_codex_provider_operator_capability.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("want exactly one migrations/*_placement_codex_provider_operator_capability.sql, got %v", matches)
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
// drops nothing; both sections bound their DDL with a lock timeout and define exactly one function.
func TestPlacementCodexOperatorDownRestoresPredecessorFunction(t *testing.T) {
	migration, prior, priorFile := codexOperatorMigrationAndPredecessor(t)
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
	if strings.Contains(down, "codex_provider_operator_v1") {
		t.Fatalf("%s Down still carries the Codex operator clause", migration)
	}
	drop := regexp.MustCompile(`(?i)\bDROP\s+FUNCTION\b`)
	if drop.MatchString(downSection) {
		t.Fatalf("%s Down drops a function: the helper functions the restored placement function calls belong to earlier migrations", migration)
	}
	upSection, _ := migrationSection(t, migration, false)
	if drop.MatchString(upSection) {
		t.Fatalf("%s Up drops a function", migration)
	}
	for _, section := range []struct{ name, text string }{{"Up", upSection}, {"Down", downSection}} {
		if !strings.Contains(section.text, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s %s lacks SET LOCAL lock_timeout = '5s'", migration, section.name)
		}
		if n := len(regexp.MustCompile(`(?i)\bCREATE\s+(OR\s+REPLACE\s+)?FUNCTION\b`).FindAllString(section.text, -1)); n != 1 {
			t.Errorf("%s %s defines %d functions, want exactly the placement function", migration, section.name, n)
		}
	}
}

// Up is the predecessor's Up function plus exactly the operator clause: removing the clause once gives the
// predecessor from the FUNCTION keyword on (so the header, every comment inside the body and every other
// clause are byte-identical, and the Up adds no comment inside the function body), the clause occurs once,
// and it sits inside the Codex provider arm right after its checker clause.
func TestPlacementCodexOperatorUpAddsOnlyTheOperatorClause(t *testing.T) {
	migration, prior, priorFile := codexOperatorMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	up := functionBlock(t, migration, upSection, placementFunction)
	if up == "" {
		t.Fatalf("%s Up does not define %s", migration, placementFunction)
	}
	if !regexp.MustCompile(`(?is)^CREATE\s+OR\s+REPLACE\s+FUNCTION\b`).MatchString(up) {
		t.Fatalf("%s Up must redefine %s with CREATE OR REPLACE FUNCTION", migration, placementFunction)
	}
	if got := strings.Count(up, "codex_provider_operator_v1"); got != 1 {
		t.Fatalf("%s Up mentions codex_provider_operator_v1 %d times, want 1", migration, got)
	}
	if got := strings.Count(up, placementCodexOperatorClause); got != 1 {
		t.Fatalf("%s Up carries the Codex operator clause %d times, want 1", migration, got)
	}
	if got := strings.Count(up, placementCodexArmWithOperator); got != 1 {
		t.Fatalf("%s Up carries the Codex provider arm with the operator clause %d times, want 1 (the clause must sit inside the Codex arm, right after its checker clause)", migration, got)
	}
	// The Claude arm keeps today's predicate: no operator term before the Codex arm opens.
	if clause, codexArm := strings.Index(up, placementCodexOperatorClause), strings.Index(up, "OR (r.harness = 'codex' AND 'codex_provider_v1'"); clause < 0 || codexArm < 0 || clause < codexArm {
		t.Fatalf("%s Up places the Codex operator clause at %d, before the Codex arm at %d", migration, clause, codexArm)
	}
	stripped := strings.Replace(up, placementCodexOperatorClause, "", 1)
	if got, want := fromFunctionKeyword(stripped), fromFunctionKeyword(prior); got != want {
		t.Fatalf("%s Up minus the Codex operator clause (%d bytes) differs from %s Up function (%d bytes)", migration, len(got), priorFile, len(want))
	}
}

// The header comment keeps the rollback advice: the claim and count queries of the current image still
// require the capability for such a run, and the current image re-applies the migration at boot, so Down is
// run only with the API stopped or the older image serving.
func TestPlacementCodexOperatorMigrationNamesItsRollbackOrder(t *testing.T) {
	migration, _, _ := codexOperatorMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	for _, want := range []string{
		"Rollback: run Down only with the API stopped or the older image serving",
		"re-applies",
	} {
		if !strings.Contains(upSection, want) {
			t.Errorf("%s header lacks %q", migration, want)
		}
	}
}
