package store_test

import (
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const codexPlacementMigration = "00521_placement_codex_provider_capability.sql"

func placementMigrationFunction(t *testing.T, section string) string {
	t.Helper()
	loc := placementFunctionHeader.FindStringIndex(section)
	if loc == nil {
		t.Fatal("missing placement function")
	}
	end := strings.Index(section[loc[0]:], "$$;")
	if end < 0 {
		t.Fatal("missing function terminator")
	}
	// The first delimiter opens the body; find its closing delimiter.
	start := strings.Index(section[loc[0]:], "$$")
	end = strings.Index(section[loc[0]+start+2:], "$$;")
	if end < 0 {
		t.Fatal("missing function terminator")
	}
	return section[loc[0] : loc[0]+start+2+end+3]
}

func codexPlacementSections(t *testing.T) (string, string) {
	t.Helper()
	raw, err := os.ReadFile("migrations/" + codexPlacementMigration)
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("missing Down")
	}
	return up, down
}

func TestCodexProviderPlacementRestoresOriginalFunction(t *testing.T) {
	raw, err := os.ReadFile("migrations/00507_placement_codex_phase_models.sql")
	if err != nil {
		t.Fatal(err)
	}
	original, _, _ := strings.Cut(string(raw), "-- +goose Down")
	up, down := codexPlacementSections(t)
	prior := placementMigrationFunction(t, original)
	if placementMigrationFunction(t, down) != prior {
		t.Fatal("Down does not restore exact 00507 Up function")
	}
	// Removing just the replacement provider clause must recover every other byte.
	oldClause := "AND (r.model_provider_key_mode IS NULL OR 'claude_provider_v1' = ANY(w.protocol_capabilities))"
	newClause := "AND (r.model_provider_key_mode IS NULL\n                      OR (r.harness = 'claude' AND 'claude_provider_v1' = ANY(w.protocol_capabilities))\n                      OR (r.harness = 'codex' AND 'codex_provider_v1' = ANY(w.protocol_capabilities)))"
	current := stripSQLCommentLines(placementMigrationFunction(t, up))
	previous := stripSQLCommentLines(prior)
	if !strings.Contains(current, newClause) || strings.Replace(current, newClause, oldClause, 1) != previous {
		t.Fatal("Up changes more than the provider clause")
	}
}

func bindCodexPlacementRun(fx *fleetFixture, run uuid.UUID) {
	fx.t.Helper()
	p, err := fx.q.InsertModelProvider(fx.ctx, store.InsertModelProviderParams{OwnerUserID: fx.userID, Name: uuid.NewString(), Engine: "codex"})
	if err != nil {
		fx.t.Fatal(err)
	}
	if err := fx.q.InsertModelProviderRevision(fx.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "openai_responses", BaseUrl: "https://example.test/v1",
		AuthStyle: "bearer", ModelMap: []byte(`{"default":{"model":"gateway"}}`),
	}); err != nil {
		fx.t.Fatal(err)
	}
	key, err := insertProviderKey(fx.ctx, fx.q, fx.userID, p.ID)
	if err != nil {
		fx.t.Fatal(err)
	}
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET harness='codex',
 anthropic_secret_id=NULL, codex_secret_id=NULL, codex_auth_mode=NULL, credential_override_secret_id=NULL,
 model_provider_id=$2, model_provider_revision=1, model_provider_key_mode='user_key',
 model_provider_key_secret_id=$3, model_provider_key_rev=(SELECT enablement_rev FROM user_secrets WHERE id=$3)
 WHERE id=$1`, run, p.ID, key.ID)
}

func TestCodexProviderPlacementMatrixLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	workers := map[string]uuid.UUID{
		"legacy":        fx.jobWorker("legacy", capOf(1), false),
		"claude":        fx.jobWorker("claude", capOf(1), false, claudeProviderCap),
		"native":        fx.jobWorker("native", capOf(1), false, "codex_harness_v1", "codex_runtime_v2", "codex_runtime_v3", "codex_runtime_v4"),
		"native-v2":     fx.jobWorker("native-v2", capOf(1), false, "codex_harness_v1", "codex_runtime_v2"),
		"codex":         fx.jobWorker("codex", capOf(1), false, "codex_harness_v1", "codex_runtime_v2", "codex_runtime_v3", "codex_runtime_v4", "codex_provider_v1"),
		"codex-v2":      fx.jobWorker("codex-v2", capOf(1), false, "codex_harness_v1", "codex_runtime_v2", "codex_provider_v1"),
		"provider-only": fx.jobWorker("provider-only", capOf(1), false, "codex_provider_v1"),
	}
	code := queuedRunWithCaps(fx, []string{})
	bindCodexPlacementRun(fx, code)
	claude := queuedRunWithCaps(fx, []string{})
	bindRunToProvider(fx, claude, "claude-placement")
	vendorClaude := queuedRunWithCaps(fx, []string{})
	vendorCode := queuedRunWithCaps(fx, []string{})
	mustExec(fx.ctx, t, fx.pool, "UPDATE runs SET harness='codex' WHERE id=$1", vendorCode)
	for _, tc := range []struct {
		name    string
		harness string
		run     uuid.UUID
		want    map[string]bool
	}{
		{"codex-provider", "codex", code, map[string]bool{"codex": true, "codex-v2": false, "native-v2": false}},
		{"unknown-provider", "unknown", code, map[string]bool{}},
		{"claude-provider", "claude", claude, map[string]bool{"claude": true}},
		{"vendor-claude", "claude", vendorClaude, map[string]bool{"legacy": true, "claude": true, "native": true, "codex": true, "provider-only": true, "native-v2": true, "codex-v2": true}},
		{"vendor-codex", "codex", vendorCode, map[string]bool{"native": true, "codex": true, "native-v2": false, "codex-v2": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := fx.pool.Query(fx.ctx, `SELECT p.worker_id FROM runs r
 CROSS JOIN LATERAL fn_placement_admitting_workers(jsonb_populate_record(r, jsonb_build_object('harness', $2::text)), 'gpt-5', now(), now()-interval '2 minutes', interval '1 hour', false, ARRAY['gpt-5']::text[]) p
 WHERE r.id=$1`, tc.run, tc.harness)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got := map[uuid.UUID]bool{}
			for rows.Next() {
				var id uuid.UUID
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got[id] = true
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			for name, id := range workers {
				if got[id] != tc.want[name] {
					t.Errorf("%s admitted=%t want %t", name, got[id], tc.want[name])
				}
			}
		})
	}
}

func TestCodexProviderPlacementRollbackLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "codex_placement_")
	// The fixtures need the head schema (model_providers columns added after 00523), so the database
	// is migrated to the head; the test then steps the placement function back: the Codex runtime v4
	// Down lands on the Codex operator migration's definition, the Codex operator
	// Down (PRD #5028 D4) lands on the Claude checker migration's definition, the Claude checker
	// Down lands on the user-scope migration's definition, the user-scope Down on the Codex checker
	// migration's, the Codex checker Down on 00545's definition, the 00545 Down on 00544's, the 00544
	// Down on 00534's, then the 00523 Down lands on 00521's definition (00534's own Down is not
	// exercised here). The replay then walks the chain forward to the live head.
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q := store.New(pool)
	owner, _ := newProductUser(ctx, t, pool)
	fx := &fleetFixture{t: t, ctx: ctx, pool: pool, q: q, userID: owner}
	run := fx.queuedJob()
	bindCodexPlacementRun(fx, run)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const definition = `SELECT pg_get_functiondef('fn_placement_admitting_workers(runs,text,timestamptz,timestamptz,interval,boolean,text[])'::regprocedure)`
	// Roll back the effort migration before walking the runtime and provider predecessors.
	var effortHead string
	if err := tx.QueryRow(ctx, definition).Scan(&effortHead); err != nil {
		t.Fatal(err)
	}
	effortMigration := migrationFileBySuffix(t, "_provider_model_effort_capability.sql")
	for _, stmt := range migrationDownStatements(t, effortMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	// runtimeV4Head is the definition after the effort Down: the Codex operator
	// migration's definition plus the codex_runtime_v4 clause. operatorHead is the Codex operator
	// migration's definition (PRD #5028 D4: the operator term at the end of the Codex provider arm on the
	// Claude checker definition). The operator Down lands on liveHead, the Claude checker migration's
	// definition (the Claude checker clause on the user-scope definition); the Claude checker Down lands
	// on userScopeHead, the user-scope definition with the run_env_v2 clause over
	// fn_run_env_capability_ok; the user-scope Down then lands on the Codex checker migration's
	// definition, which is the head the rest of the chain steps back from. All migrations are looked
	// up by name, so a renumber on landing does not break the test.
	var runtimeV4Head string
	if err := tx.QueryRow(ctx, definition).Scan(&runtimeV4Head); err != nil {
		t.Fatal(err)
	}
	const effortClause = "\n                 AND (r.model_provider_key_mode IS NULL OR fn_provider_effort_protocol_admits(w.protocol_capabilities, r.model_provider_id, r.model_provider_revision))"
	if want := strings.Replace(effortHead, effortClause, "", 1); want == effortHead || runtimeV4Head != want {
		t.Fatal("effort Down did not restore exactly the Codex runtime v4 definition")
	}
	const runtimeV4Clause = " AND 'codex_runtime_v4' = ANY(w.protocol_capabilities)"
	operatorHead := strings.Replace(runtimeV4Head, runtimeV4Clause, "", 1)
	if operatorHead == runtimeV4Head {
		t.Fatal("live head definition carries no codex_runtime_v4 clause")
	}
	runtimeV4Migration := migrationFileBySuffix(t, "_codex_runtime_v4.sql")
	for _, stmt := range migrationDownStatements(t, runtimeV4Migration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var afterRuntimeV4Down string
	if err := tx.QueryRow(ctx, definition).Scan(&afterRuntimeV4Down); err != nil {
		t.Fatal(err)
	}
	if afterRuntimeV4Down != operatorHead {
		t.Fatal("Codex runtime v4 Down did not restore exactly the Codex operator definition")
	}
	const codexOperatorClause = " AND (r.model_provider_key_mode IS DISTINCT FROM 'operator_key' OR 'codex_provider_operator_v1' = ANY(w.protocol_capabilities))"
	liveHead := strings.Replace(operatorHead, codexOperatorClause, "", 1)
	if liveHead == operatorHead {
		t.Fatal("live head definition carries no codex_provider_operator_v1 clause")
	}
	operatorMigration := migrationFileBySuffix(t, "_placement_codex_provider_operator_capability.sql")
	for _, stmt := range migrationDownStatements(t, operatorMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var afterOperatorDown string
	if err := tx.QueryRow(ctx, definition).Scan(&afterOperatorDown); err != nil {
		t.Fatal(err)
	}
	if afterOperatorDown != liveHead {
		t.Fatal("Codex operator Down did not restore exactly the Claude checker definition")
	}
	const claudeCheckerClause = " AND (r.kind <> 'cross_check' OR 'claude_provider_checker_v1' = ANY(w.protocol_capabilities))"
	userScopeHead := strings.Replace(liveHead, claudeCheckerClause, "", 1)
	if userScopeHead == liveHead {
		t.Fatal("live head definition carries no claude_provider_checker_v1 clause")
	}
	claudeCheckerMigration := migrationFileBySuffix(t, "_placement_claude_provider_checker_capability.sql")
	for _, stmt := range migrationDownStatements(t, claudeCheckerMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var afterClaudeCheckerDown string
	if err := tx.QueryRow(ctx, definition).Scan(&afterClaudeCheckerDown); err != nil {
		t.Fatal(err)
	}
	if afterClaudeCheckerDown != userScopeHead {
		t.Fatal("Claude checker Down did not restore exactly the user-scope definition")
	}
	// The Claude checker Down leaves the user-scope helpers alone: the placement function it restores
	// still calls them, and only the user-scope Down drops them.
	var userScopeHelpers int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('fn_run_env_capability_ok', 'fn_run_env_effective_versions')`).Scan(&userScopeHelpers); err != nil || userScopeHelpers != 2 {
		t.Fatalf("helper functions after the Claude checker Down: %d (%v), want both left in place", userScopeHelpers, err)
	}
	userScopeMigration := migrationFileBySuffix(t, "_run_env_user_scope.sql")
	for _, stmt := range migrationDownStatements(t, userScopeMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var head string
	if err := tx.QueryRow(ctx, definition).Scan(&head); err != nil {
		t.Fatal(err)
	}
	if head == userScopeHead || !strings.Contains(head, "'run_env_v1' = ANY(w.protocol_capabilities)") || strings.Contains(head, "fn_run_env_capability_ok") {
		t.Fatal("user-scope Down did not restore the run_env_v1 claim clause")
	}
	// The helpers the 00561 Up created are gone after its Down, and a retried Up recreates them.
	var helpers int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('fn_run_env_capability_ok', 'fn_run_env_effective_versions')`).Scan(&helpers); err != nil || helpers != 0 {
		t.Fatalf("helper functions left after the user-scope Down: %d (%v)", helpers, err)
	}
	// judgeHead is the 00545 definition: the head minus the Codex checker clause (looked up by name, so
	// a renumber on landing does not break the test).
	const codexCheckerClause = " AND (r.kind <> 'cross_check' OR 'codex_provider_checker_v1' = ANY(w.protocol_capabilities))"
	judgeHead := strings.Replace(head, codexCheckerClause, "", 1)
	if judgeHead == head {
		t.Fatal("head definition carries no codex_provider_checker_v1 clause")
	}
	checkerMigration := migrationFileBySuffix(t, "_placement_codex_provider_checker_capability.sql")
	for _, stmt := range migrationDownStatements(t, checkerMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var afterCheckerDown string
	if err := tx.QueryRow(ctx, definition).Scan(&afterCheckerDown); err != nil {
		t.Fatal(err)
	}
	if afterCheckerDown != judgeHead {
		t.Fatal("checker Down did not restore exactly the 00545 definition")
	}
	// runEnvHead is the 00544 definition: the 00545 definition minus its Codex judge clause.
	const codexJudgeClause = " AND (r.kind <> 'judge' OR 'codex_provider_judge_v1' = ANY(w.protocol_capabilities))"
	runEnvHead := strings.Replace(judgeHead, codexJudgeClause, "", 1)
	if runEnvHead == judgeHead {
		t.Fatal("head definition carries no codex_provider_judge_v1 clause")
	}
	for _, stmt := range migrationDownStatements(t, "00545_placement_codex_provider_judge_capability.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var afterCodexDown string
	if err := tx.QueryRow(ctx, definition).Scan(&afterCodexDown); err != nil {
		t.Fatal(err)
	}
	if afterCodexDown != runEnvHead {
		t.Fatal("00545 Down did not restore exactly the 00544 definition")
	}
	// latest is the 00534 definition: the 00544 definition minus the run-env block.
	latest, changed := stripRunEnvBlock(runEnvHead)
	if !changed {
		t.Fatal("00544 definition carries no run_env_v1 block")
	}
	for _, stmt := range migrationDownStatements(t, "00544_run_env_placement.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var afterRunEnvDown string
	if err := tx.QueryRow(ctx, definition).Scan(&afterRunEnvDown); err != nil {
		t.Fatal(err)
	}
	if afterRunEnvDown == runEnvHead || afterRunEnvDown != latest {
		t.Fatal("00544 Down did not restore exactly the 00534 definition")
	}
	for _, stmt := range migrationDownStatements(t, "00523_codex_runtime_v3.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	var current string
	if err := tx.QueryRow(ctx, definition).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT guarded_down"); err != nil {
		t.Fatal(err)
	}
	var refusal error
	for _, stmt := range migrationDownStatements(t, codexPlacementMigration) {
		if _, refusal = tx.Exec(ctx, stmt); refusal != nil {
			break
		}
	}
	if refusal == nil || !strings.Contains(refusal.Error(), "refusing to roll back 00521") {
		t.Fatalf("Down refusal=%v", refusal)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT guarded_down"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM runs WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range migrationDownStatements(t, codexPlacementMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("migrations/00507_placement_codex_phase_models.sql")
	if err != nil {
		t.Fatal(err)
	}
	prior, _, _ := strings.Cut(string(raw), "-- +goose Down")
	var restored string
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, placementMigrationFunction(t, prior)); err != nil {
		t.Fatal(err)
	}
	var expected string
	if err := tx.QueryRow(ctx, definition).Scan(&expected); err != nil {
		t.Fatal(err)
	}
	if restored != expected {
		t.Fatal("Down definition differs from original Up")
	}
	for _, stmt := range migrationUpStatements(t, codexPlacementMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != current {
		t.Fatal("00521 Down/Up roundtrip changed boundary definition")
	}
	for _, stmt := range migrationUpStatements(t, "00523_codex_runtime_v3.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	// 00523 Up is the immediate predecessor of 00534: the 00534 definition minus its judge clause.
	if want := strings.Replace(latest, " AND (r.kind <> 'judge' OR 'claude_provider_judge_v1' = ANY(w.protocol_capabilities))", "", 1); restored != want || want == latest {
		t.Fatal("00523 Up did not restore the exact pre-00534 definition")
	}
	// Each later placement migration is replayed in order; the last one must land the live head.
	for _, stmt := range migrationUpStatements(t, "00534_placement_provider_judge_capability.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != latest {
		t.Fatal("00534 Up did not restore exact latest definition")
	}
	for _, stmt := range migrationUpStatements(t, "00544_run_env_placement.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != runEnvHead {
		t.Fatal("00544 Up did not restore the exact 00544 definition")
	}
	for _, stmt := range migrationUpStatements(t, "00545_placement_codex_provider_judge_capability.sql") {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != judgeHead {
		t.Fatal("00545 Up did not restore the exact 00545 definition")
	}
	for _, stmt := range migrationUpStatements(t, checkerMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != head {
		t.Fatal("checker Up did not restore the exact checker-migration definition")
	}
	for _, stmt := range migrationUpStatements(t, userScopeMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != userScopeHead {
		t.Fatal("user-scope Up did not restore the exact user-scope definition")
	}
	for _, stmt := range migrationUpStatements(t, claudeCheckerMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != liveHead {
		t.Fatal("Claude checker Up did not restore the exact Claude checker definition")
	}
	for _, stmt := range migrationUpStatements(t, operatorMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != operatorHead {
		t.Fatal("Codex operator Up did not restore the exact Codex operator definition")
	}
	for _, stmt := range migrationUpStatements(t, runtimeV4Migration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != runtimeV4Head {
		t.Fatal("Codex runtime v4 Up did not restore the exact live head definition")
	}
	for _, stmt := range migrationUpStatements(t, effortMigration) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, definition).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != effortHead {
		t.Fatal("effort migration Up did not restore the exact live head definition")
	}
}

// stripRunEnvBlock removes the run_env_v1 claim clause and the comment lines directly above it from a
// function definition, and reports whether it removed anything.
func stripRunEnvBlock(def string) (string, bool) {
	var out []string
	changed := false
	for _, line := range strings.Split(def, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "AND ('run_env_v1' = ANY(") {
			changed = true
			for len(out) > 0 && strings.HasPrefix(strings.TrimSpace(out[len(out)-1]), "--") {
				out = out[:len(out)-1]
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), changed
}

// migrationFileBySuffix returns the one migration file whose name ends in suffix, so a test follows
// the migration across a renumber.
func migrationFileBySuffix(t *testing.T, suffix string) string {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			if found != "" {
				t.Fatalf("two migrations end in %s", suffix)
			}
			found = e.Name()
		}
	}
	if found == "" {
		t.Fatalf("no migration ends in %s", suffix)
	}
	return found
}
