package store_test

import (
	"embed"
	"errors"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

//go:embed migrations/*_eval_trial_holdouts.sql
var trialHoldoutMigration embed.FS

func TestTrialHoldoutRollbackTeardownLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "trial_holdout_down_")
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	names, err := fs.Glob(trialHoldoutMigration, "migrations/*_eval_trial_holdouts.sql")
	if err != nil || len(names) != 1 {
		t.Fatalf("find trial holdout migration: %v, %v", names, err)
	}
	sql, err := trialHoldoutMigration.ReadFile(names[0])
	if err != nil {
		t.Fatal(err)
	}
	_, down, found := strings.Cut(string(sql), "-- +goose Down\n")
	if !found {
		t.Fatal("trial holdout migration has no Down")
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	for _, stopped := range []bool{false, true} {
		name := "pending cleanup refuses"
		if stopped {
			name = "acknowledged cleanup allows downgrade"
		}
		t.Run(name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `INSERT INTO eval_holdout_provisions (attempt_id, namespace, stopping, trial, stopped, cleaned_at)
				VALUES (gen_random_uuid(), '', true, true, $1, CASE WHEN $1 THEN clock_timestamp() END)`, stopped); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, down); stopped {
				if err != nil {
					t.Fatalf("Down with acknowledged cleanup: %v", err)
				}
				var remaining int
				if err := tx.QueryRow(ctx, "SELECT count(*) FROM eval_holdout_provisions").Scan(&remaining); err != nil || remaining != 0 {
					t.Fatalf("retained provision rows=%d err=%v", remaining, err)
				}
			} else {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || !strings.Contains(pgErr.Message, "cannot remove trial holdout storage") {
					t.Fatalf("Down with pending cleanup: %v", err)
				}
			}
		})
	}

	// Rolling back only the feature DDL must keep the preceding standalone
	// index usable for a retry. Rolling back the pair removes it.
	prefix, _, _ := strings.Cut(path.Base(names[0]), "_")
	featureVersion, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDownTo(ctx, dsn, featureVersion-1); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("reapply feature with the parent index migration still applied: %v", err)
	}
	if err := store.MigrateDownTo(ctx, dsn, featureVersion-2); err != nil {
		t.Fatal(err)
	}
	var removed bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('eval_trials_eval_id_id_key') IS NULL").Scan(&removed); err != nil || !removed {
		t.Fatalf("parent index remains after rolling back both migrations: removed=%t err=%v", removed, err)
	}

}
