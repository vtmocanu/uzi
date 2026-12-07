package store_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestCodexOperatorMigrationRoundTripLiveDB(t *testing.T) {
	m := operatorMigration(t, "model_providers_codex_operator_mode")
	ctx, dsn, pool := sharedDB(t, "codex_op_mode_", m.predecessor)
	claude := newOperatorProvider(ctx, t, store.New(pool), "claude-control").ID
	codex := uuid.New()
	const insert = `INSERT INTO model_providers
        (id, name, engine, current_revision, credential_mode, scope_owner_id)
        VALUES ($1, 'codex-staged', 'codex', 1, 'operator_key', $2)`
	const constraint = "model_providers_operator_engine_check"
	checkValidated := func() bool {
		t.Helper()
		return scalar[bool](ctx, t, pool, `SELECT EXISTS (SELECT 1 FROM pg_constraint
			WHERE conrelid = 'model_providers'::regclass AND conname = $1 AND convalidated)`, constraint)
	}
	up := func() {
		t.Helper()
		if err := store.MigrateTo(ctx, dsn, m.version); err != nil {
			t.Fatal(err)
		}
		mustExec(ctx, t, pool, insert, codex, uuid.Nil)
	}

	if !checkValidated() {
		t.Fatal("the predecessor lacks the validated operator engine constraint")
	}
	up()
	err := store.MigrateDownTo(ctx, dsn, m.predecessor)
	wantPgError(t, "Down with a Codex operator definition", err, "P0001",
		"refusing to roll back Codex operator mode: Codex operator-key provider definition(s) exist")
	if head := appliedVersion(ctx, t, pool); head != m.version {
		t.Errorf("refused Down left head %d, want %d", head, m.version)
	}
	if n := scalar[int](ctx, t, pool, `SELECT count(*) FROM model_providers WHERE id = $1 AND engine = 'codex' AND credential_mode = 'operator_key'`, codex); n != 1 {
		t.Errorf("refused Down left %d Codex operator definitions, want 1", n)
	}

	mustExec(ctx, t, pool, `DELETE FROM model_providers WHERE id = $1`, codex)
	if err := store.MigrateDownTo(ctx, dsn, m.predecessor); err != nil {
		t.Fatal(err)
	}
	if !checkValidated() {
		t.Error("Down did not restore the validated operator engine constraint")
	}
	if n := scalar[int](ctx, t, pool, `SELECT count(*) FROM model_providers WHERE id = $1 AND engine = 'claude' AND credential_mode = 'operator_key'`, claude); n != 1 {
		t.Errorf("Down left %d Claude operator definitions, want 1", n)
	}
	_, err = pool.Exec(ctx, insert, codex, uuid.Nil)
	wantViolation(t, "a Codex operator definition after Down", err, "23514", constraint)
	up()
}
