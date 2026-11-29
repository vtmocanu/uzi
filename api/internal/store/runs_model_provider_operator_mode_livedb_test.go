package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4540 M2 m3a against real Postgres: the runs mode CHECK widened to admit 'operator_key' (added NOT
// VALID by one migration and validated by the next) and their guarded Downs. Every test stands its own
// isolated database. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh.

const (
	runsOperatorModeMigration         = "runs_model_provider_operator_mode"
	runsOperatorModeValidateMigration = "validate_runs_model_provider_operator_mode"
	runsModeCheck                     = "runs_model_provider_key_mode_check"
)

// operatorBoundRun inserts a terminal run bound to an organization-funded definition with the given key mode.
func operatorBoundRun(ctx context.Context, t *testing.T, pool *pgxpool.Pool, def uuid.UUID, mode string) (uuid.UUID, error) {
	t.Helper()
	user, _ := newProductUser(ctx, t, pool)
	conn, repo, run := uuid.New(), uuid.New(), uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext) VALUES($1,$2,'github','https://example.com','bot',1,'x')`, conn, user)
	mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch) VALUES($1,$2,1,'example/opmode','https://example.com/opmode','main')`, repo, conn)
	_, err := pool.Exec(ctx, `INSERT INTO runs(id,user_id,repo_id,kind,branch,issue_title,issue_description,harness,status,
		model_provider_id,model_provider_revision,model_provider_key_mode,model_provider_key_secret_id,model_provider_key_rev)
		VALUES($1,$2,$3,'task','b','t','d','claude','completed',$4,1,$5,$6,1)`, run, user, repo, def, mode, uuid.New())
	return run, err
}

func modeCheckValidated(ctx context.Context, t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	return scalar[bool](ctx, t, pool, `SELECT convalidated FROM pg_constraint WHERE conrelid = 'runs'::regclass AND conname = $1`, runsModeCheck)
}

// TestRunsOperatorModeDownGuardsLiveDB: a terminal operator-bound run makes each Down refuse with its own
// sentinel, changing nothing; once the row is deleted the Down proceeds, and the restored CHECK admits
// user_key only (validated, so the restore is a plain ADD CONSTRAINT).
func TestRunsOperatorModeDownGuardsLiveDB(t *testing.T) {
	add, validate := operatorMigration(t, runsOperatorModeMigration), operatorMigration(t, runsOperatorModeValidateMigration)
	if validate.predecessor != add.version {
		t.Fatalf("the validation migration %d does not directly follow %d", validate.version, add.version)
	}
	for _, c := range []struct {
		name     string
		m        opMigration
		sentinel string
	}{
		{"the validation Down", validate, "refusing to roll back 00564: run(s) are still bound to an organization-funded provider; delete them explicitly before downgrading"},
		{"the widening Down", add, "refusing to roll back 00563: run(s) are still bound to an organization-funded provider; delete them explicitly before downgrading"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, dsn, pool := sharedDB(t, "runs_opmode_down_", c.m.version)
			def := grantsInsertOperatorDef(ctx, t, pool, "opmode-"+uuid.NewString()[:8])
			run, err := operatorBoundRun(ctx, t, pool, def, "operator_key")
			if err != nil {
				t.Fatalf("a terminal operator-bound run is refused at version %d: %v", c.m.version, err)
			}
			wantPgError(t, "the guarded Down", store.MigrateDownTo(ctx, dsn, c.m.predecessor), "P0001", c.sentinel)
			if head := appliedVersion(ctx, t, pool); head != c.m.version {
				t.Errorf("a refused Down moved the goose head to %d, want %d", head, c.m.version)
			}
			if n := scalar[int](ctx, t, pool, `SELECT count(*) FROM runs WHERE id = $1 AND model_provider_key_mode = 'operator_key'`, run); n != 1 {
				t.Errorf("the operator-bound run is gone or rewritten after a refused Down (count %d)", n)
			}
			// The mode CHECK still admits the organization mode: the refusal ran before the constraint swap.
			if _, err := operatorBoundRun(ctx, t, pool, def, "operator_key"); err != nil {
				t.Errorf("the mode CHECK stopped admitting operator_key after a refused Down: %v", err)
			}

			// Delete the operator-bound rows: the Down now proceeds.
			mustExec(ctx, t, pool, `DELETE FROM runs WHERE model_provider_key_mode = 'operator_key'`)
			if err := store.MigrateDownTo(ctx, dsn, c.m.predecessor); err != nil {
				t.Fatalf("the Down with no operator-bound run: %v", err)
			}
			if head := appliedVersion(ctx, t, pool); head != c.m.predecessor {
				t.Fatalf("head after the Down = %d, want %d", head, c.m.predecessor)
			}
			if c.m.version == add.version {
				// The widening is gone: the restored CHECK admits user_key only, and it is validated.
				if _, err := operatorBoundRun(ctx, t, pool, def, "operator_key"); err == nil {
					t.Error("the restored CHECK still admits operator_key")
				} else {
					wantViolation(t, "an operator_key run under the restored CHECK", err, "23514", runsModeCheck)
				}
				if _, err := operatorBoundRun(ctx, t, pool, def, "user_key"); err != nil {
					t.Errorf("the restored CHECK refuses user_key: %v", err)
				}
				if !modeCheckValidated(ctx, t, pool) {
					t.Error("the restored mode CHECK is not validated")
				}
			}
		})
	}
}

// TestRunsOperatorModeMigrationShapeLiveDB: 00563 adds the widened CHECK NOT VALID and 00564 validates it;
// the all-or-none binding CHECK is untouched; each Down locks runs, ACCESS EXCLUSIVE, before its guard; and
// neither file opts out of goose's transaction.
func TestRunsOperatorModeMigrationShapeLiveDB(t *testing.T) {
	add, validate := operatorMigration(t, runsOperatorModeMigration), operatorMigration(t, runsOperatorModeValidateMigration)
	ctx, _, pool := sharedDB(t, "runs_opmode_shape_", add.version)
	if modeCheckValidated(ctx, t, pool) {
		t.Error("00563 added the widened mode CHECK already validated; it must be NOT VALID")
	}
	const bindingCheck = `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'runs'::regclass AND conname = 'runs_model_provider_binding_check'`
	binding := scalar[string](ctx, t, pool, bindingCheck)
	_, _, vpool := sharedDB(t, "runs_opmode_shape_v_", validate.version)
	if got := scalar[string](ctx, t, vpool, bindingCheck); got != binding {
		t.Errorf("the all-or-none binding CHECK changed: %s -> %s", binding, got)
	}
	if !modeCheckValidated(ctx, t, vpool) {
		t.Error("00564 left the widened mode CHECK NOT VALID")
	}
	if def := scalar[string](ctx, t, vpool, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'runs'::regclass AND conname = $1`, runsModeCheck); !strings.Contains(def, "operator_key") || !strings.Contains(def, "user_key") {
		t.Errorf("the mode CHECK = %s, want it to admit user_key and operator_key", def)
	}
	for _, c := range []struct {
		name string
		m    opMigration
	}{{runsOperatorModeMigration, add}, {runsOperatorModeValidateMigration, validate}} {
		path := fmt.Sprintf("migrations/%05d_%s.sql", c.m.version, c.name)
		raw, err := os.ReadFile(path) //nolint:gosec // G304: a path built from this package's own migrations dir and a constant name, read-only.
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if strings.Contains(text, "NO TRANSACTION") {
			t.Errorf("%s opts out of the per-file transaction", path)
		}
		for _, want := range []string{"-- +goose Up\nSET LOCAL lock_timeout = '5s';", "-- +goose Down\nSET LOCAL lock_timeout = '5s';"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
		down := text[strings.Index(text, "-- +goose Down"):]
		lock := strings.Index(down, "LOCK TABLE runs IN ACCESS EXCLUSIVE MODE;")
		guard := strings.Index(down, "DO $$")
		if lock < 0 || guard < 0 || lock > guard {
			t.Errorf("%s Down: LOCK TABLE runs@%d, first DO $$ guard@%d; want the lock first", path, lock, guard)
		}
	}
}
