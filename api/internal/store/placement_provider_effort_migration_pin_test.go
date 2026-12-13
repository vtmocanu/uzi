package store_test

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Issue #5115 D5: the per-model effort capability migration. Like the Codex operator migration it composes
// on the placement function as the latest earlier migration left it, so a rebuilt Up cannot drop a
// predecessor clause and Down restores the predecessor exactly before dropping the helper. Everything here
// is derived: the migration is found by its name suffix and the predecessor is the Up definition of the
// highest-numbered earlier migration that defines the function, so a renumber on landing, or another
// placement migration landing first, does not break the pin.
const (
	providerEffortHelper = "fn_provider_effort_protocol_admits"
	// placementProviderEffortClause is the one conjunct the Up adds to the placement function, on its own line
	// directly after the engine provider arm (the leading newline belongs to the clause, so removing it once
	// restores the predecessor byte for byte).
	placementProviderEffortClause = "\n                 AND (r.model_provider_key_mode IS NULL OR fn_provider_effort_protocol_admits(w.protocol_capabilities, r.model_provider_id, r.model_provider_revision))"
	// placementCodexArmEnd is the end of the provider arm the conjunct follows.
	placementCodexArmEnd = "'codex_provider_operator_v1' = ANY(w.protocol_capabilities))))"
)

func providerEffortMigrationAndPredecessor(t *testing.T) (migration, prior, priorFile string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("migrations", "*_provider_model_effort_capability.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("want exactly one migrations/*_provider_model_effort_capability.sql, got %v", matches)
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

// Up is the predecessor's Up function plus exactly the effort conjunct: removing it once gives the predecessor
// from the FUNCTION keyword on (header, every comment inside the body and every other clause byte-identical, no
// comment added inside the body), it occurs once, and it is a separate conjunct right after the provider arm.
func TestPlacementProviderEffortUpAddsOnlyTheEffortConjunct(t *testing.T) {
	migration, prior, priorFile := providerEffortMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	up := functionBlock(t, migration, upSection, placementFunction)
	if up == "" {
		t.Fatalf("%s Up does not define %s", migration, placementFunction)
	}
	if !regexp.MustCompile(`(?is)^CREATE\s+OR\s+REPLACE\s+FUNCTION\b`).MatchString(up) {
		t.Fatalf("%s Up must redefine %s with CREATE OR REPLACE FUNCTION", migration, placementFunction)
	}
	if got := strings.Count(up, providerEffortHelper); got != 1 {
		t.Fatalf("%s Up's placement function calls %s %d times, want 1", migration, providerEffortHelper, got)
	}
	if got := strings.Count(up, placementProviderEffortClause); got != 1 {
		t.Fatalf("%s Up carries the effort conjunct %d times, want 1", migration, got)
	}
	if got := strings.Count(up, placementCodexArmEnd+placementProviderEffortClause+"\n"); got != 1 {
		t.Fatalf("%s Up must place the effort conjunct directly after the engine provider arm, as its own conjunct (found %d)", migration, got)
	}
	stripped := strings.Replace(up, placementProviderEffortClause, "", 1)
	if got, want := fromFunctionKeyword(stripped), fromFunctionKeyword(prior); got != want {
		t.Fatalf("%s Up minus the effort conjunct (%d bytes) differs from %s Up function (%d bytes)", migration, len(got), priorFile, len(want))
	}
}

// Down restores the predecessor's Up function exactly (CREATE OR REPLACE, header and every clause) BEFORE it
// drops the helper, so the restored function never calls a dropped one; both sections bound their DDL with a
// lock timeout.
func TestPlacementProviderEffortDownRestoresPredecessorThenDropsHelper(t *testing.T) {
	migration, prior, priorFile := providerEffortMigrationAndPredecessor(t)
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
	if strings.Contains(down, providerEffortHelper) {
		t.Fatalf("%s Down's restored placement function still carries the effort conjunct", migration)
	}
	drop := regexp.MustCompile(`(?i)\bDROP\s+FUNCTION\s+` + providerEffortHelper + `\s*\(\s*text\[\]\s*,\s*uuid\s*,\s*int\s*\)`)
	dropLoc := drop.FindStringIndex(downSection)
	if dropLoc == nil {
		t.Fatalf("%s Down must DROP FUNCTION %s(text[], uuid, int)", migration, providerEffortHelper)
	}
	if restore := strings.Index(downSection, down); restore < 0 || restore > dropLoc[0] {
		t.Fatalf("%s Down drops the helper before restoring the placement function", migration)
	}
	if got := len(regexp.MustCompile(`(?i)\bDROP\s+FUNCTION\b`).FindAllString(downSection, -1)); got != 1 {
		t.Fatalf("%s Down drops %d functions, want exactly the helper", migration, got)
	}
	upSection, _ := migrationSection(t, migration, false)
	if regexp.MustCompile(`(?i)\bDROP\s+FUNCTION\b`).MatchString(upSection) {
		t.Fatalf("%s Up drops a function", migration)
	}
	for _, section := range []struct {
		name, text string
		creates    int
	}{{"Up", upSection, 2}, {"Down", downSection, 1}} {
		if !strings.Contains(section.text, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s %s lacks SET LOCAL lock_timeout = '5s'", migration, section.name)
		}
		if n := len(regexp.MustCompile(`(?i)\bCREATE\s+(OR\s+REPLACE\s+)?FUNCTION\b`).FindAllString(section.text, -1)); n != section.creates {
			t.Errorf("%s %s defines %d functions, want %d", migration, section.name, n, section.creates)
		}
	}
}

// The helper is the one shared predicate: STABLE and PARALLEL SAFE, admitting on an unbound run, on the
// capability, or on a revision without an effort key (a missing revision row included), and testing key
// PRESENCE through jsonpath so a malformed stored value fails closed.
func TestPlacementProviderEffortHelperBody(t *testing.T) {
	migration, _, _ := providerEffortMigrationAndPredecessor(t)
	upSection, _ := migrationSection(t, migration, false)
	helper := functionBlock(t, migration, upSection, providerEffortHelper)
	if helper == "" {
		t.Fatalf("%s Up does not define %s", migration, providerEffortHelper)
	}
	if !regexp.MustCompile(`(?is)^CREATE\s+FUNCTION\s+` + providerEffortHelper + `\(\s*caps\s+text\[\]\s*,\s*p_provider\s+uuid\s*,\s*p_revision\s+int\s*\)\s+RETURNS\s+boolean\s+LANGUAGE\s+sql\s+STABLE\s+PARALLEL\s+SAFE\b`).MatchString(helper) {
		t.Fatalf("%s helper header is not CREATE FUNCTION %s(caps text[], p_provider uuid, p_revision int) RETURNS boolean LANGUAGE sql STABLE PARALLEL SAFE:\n%s", migration, providerEffortHelper, helper)
	}
	flat := strings.Join(strings.Fields(helper), " ")
	for _, want := range []string{
		"SELECT COALESCE( p_provider IS NULL OR 'provider_model_effort_v1' = ANY(caps) OR NOT EXISTS (SELECT 1 FROM model_provider_revisions v WHERE v.provider_id = p_provider AND v.revision = p_revision AND jsonb_path_exists(v.model_map, '$.*.effort')), false) $$;",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("%s helper body lacks %q", migration, want)
		}
	}
	for _, want := range []string{
		"Rollback: run Down only with the API stopped or the older image serving",
		"A MISSING revision row admits",
		"key PRESENCE",
	} {
		if !strings.Contains(upSection, want) {
			t.Errorf("%s header lacks %q", migration, want)
		}
	}
}
