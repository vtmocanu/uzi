package store

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// The Claude provider arm as the predecessor (the user-scope migration) left it is
	// claudeProviderJudgeKeptArm; claudeProviderCheckerNewArm is the arm the Claude checker migration writes.
	claudeProviderCheckerNewArm = "OR (r.harness = 'claude' AND 'claude_provider_v1' = ANY(w.protocol_capabilities) AND (r.kind <> 'judge' OR 'claude_provider_judge_v1' = ANY(w.protocol_capabilities)) AND (r.kind <> 'cross_check' OR 'claude_provider_checker_v1' = ANY(w.protocol_capabilities)))"
	// The user-scope run_env clause both definitions carry (PRD #4416 M4), and the helper functions it calls.
	userScopeRunEnvClause = "fn_run_env_capability_ok(w.protocol_capabilities"
)

// claudeProviderCheckerMigrationDB migrates a fresh child database to the highest version below the Claude
// checker capability migration and returns it with that predecessor and the migration's own version, both
// looked up by name so a renumber on landing does not break the test.
func claudeProviderCheckerMigrationDB(t *testing.T) (*pgxpool.Pool, string, int64, int64) {
	t.Helper()
	if os.Getenv("UZI_TEST_DATABASE_URL") == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run through owned store-IT runner")
	}
	v := migrationVersionByName(t, "placement_claude_provider_checker_capability")
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	var predecessor int64
	for _, entry := range entries {
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if n < v && n > predecessor {
			predecessor = n
		}
	}
	if predecessor == 0 {
		t.Fatal("no predecessor migration")
	}
	pool, dsn := codexJudgeMigrationDB(t, predecessor)
	return pool, dsn, predecessor, v
}

// runEnvHelperCount is how many of the two user-scope helper functions exist.
func runEnvHelperCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_proc WHERE proname IN ('fn_run_env_capability_ok', 'fn_run_env_effective_versions')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Up adds only the Claude checker clause to the Claude provider arm and keeps every other clause (the
// Claude judge clause, the Codex judge and checker clauses and the user-scope run_env clause); Down
// restores the predecessor's definition byte for byte and leaves the user-scope helper functions in place;
// a retried Up lands the same definition; Goose records each step.
func TestPlacementClaudeProviderCheckerMigrationRoundTripLiveDB(t *testing.T) {
	pool, dsn, p, v := claudeProviderCheckerMigrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	before := runtimeV3Definition(t, pool)
	if strings.Contains(before, "claude_provider_checker_v1") || strings.Count(before, claudeProviderJudgeKeptArm) != 1 {
		t.Fatal("predecessor definition is not the pre-Claude-checker-capability function")
	}
	if strings.Count(before, "codex_provider_checker_v1") != 1 || !strings.Contains(before, userScopeRunEnvClause) {
		t.Fatal("predecessor definition lacks the Codex checker clause or the user-scope run_env clause")
	}
	if got := runEnvHelperCount(t, pool); got != 2 {
		t.Fatalf("predecessor has %d run_env helper functions, want 2", got)
	}
	runtimeV3AssertVersion(t, pool, p)
	if err := MigrateTo(ctx, dsn, v); err != nil {
		t.Fatal(err)
	}
	after := runtimeV3Definition(t, pool)
	if strings.Count(after, "claude_provider_checker_v1") != 1 || strings.Count(after, claudeProviderCheckerNewArm) != 1 {
		t.Fatal("committed Up did not add the Claude checker clause once")
	}
	if strings.Count(after, "codex_provider_checker_v1") != 1 || !strings.Contains(after, userScopeRunEnvClause) {
		t.Fatal("committed Up lost the Codex checker clause or the user-scope run_env clause")
	}
	if strings.Replace(after, claudeProviderCheckerNewArm, claudeProviderJudgeKeptArm, 1) != before {
		t.Fatal("Up changed more than the Claude provider arm")
	}
	if got := runEnvHelperCount(t, pool); got != 2 {
		t.Fatalf("after Up there are %d run_env helper functions, want 2", got)
	}
	runtimeV3AssertVersion(t, pool, v)
	if err := MigrateDownTo(ctx, dsn, p); err != nil {
		t.Fatal(err)
	}
	if down := runtimeV3Definition(t, pool); down != before {
		t.Fatal("committed Down did not restore the exact predecessor function definition")
	}
	if got := runEnvHelperCount(t, pool); got != 2 {
		t.Fatalf("after Down there are %d run_env helper functions, want 2 (the user-scope migration owns them)", got)
	}
	runtimeV3AssertVersion(t, pool, p)
	var applied bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=$1 AND is_applied)", v).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("Goose Down metadata still marks the Claude checker capability migration applied")
	}
	if err := MigrateTo(ctx, dsn, v); err != nil {
		t.Fatalf("retry Up: %v", err)
	}
	if runtimeV3Definition(t, pool) != after {
		t.Fatal("retry Up changed the function definition")
	}
	runtimeV3AssertVersion(t, pool, v)
}
