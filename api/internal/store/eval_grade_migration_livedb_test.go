package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalGradeMigrationRolloutLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "eval_grading_rollout_")
	migrations, err := filepath.Glob("migrations/*_eval_grading.sql")
	if err != nil || len(migrations) != 1 {
		t.Fatalf("grading migration: %v %v", migrations, err)
	}
	prefix, _, _ := strings.Cut(filepath.Base(migrations[0]), "_")
	version, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	up := func(ctx context.Context) error { return store.MigrateTo(ctx, dsn, version) }
	if err := store.MigrateTo(ctx, dsn, version-1); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Renumbering can leave gaps between migrations. The Down invariant is
	// restoration of the applied baseline, whichever number that baseline has.
	var baselineVersion int64
	if err := pool.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&baselineVersion); err != nil {
		t.Fatal(err)
	}
	down := func(ctx context.Context) error { return store.MigrateDownTo(ctx, dsn, baselineVersion) }

	assertSchema := func(up bool) {
		t.Helper()
		var recorded int64
		var table, config, kind bool
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT max(version_id) FROM goose_db_version WHERE is_applied),
			to_regclass('eval_gradings') IS NOT NULL,
			EXISTS (SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema() AND table_name='evals' AND column_name='grade_config'),
			(SELECT pg_get_constraintdef(oid) LIKE '%eval_grade%' FROM pg_constraint
				WHERE conrelid='runs'::regclass AND conname='runs_kind_check')`).Scan(&recorded, &table, &config, &kind); err != nil {
			t.Fatal(err)
		}
		expected := baselineVersion
		if up {
			expected = version
		}
		if recorded != expected || table != up || config != up || kind != up {
			t.Fatalf("schema changed partially: version=%d table=%t config=%t kind=%t, want %d all=%t", recorded, table, config, kind, expected, up)
		}
	}
	timeout := func(migrate func(context.Context) error) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "LOCK TABLE runs IN ACCESS SHARE MODE"); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var pgErr *pgconn.PgError
		if err := migrate(bounded); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("migration should fail with a lock timeout: %v", err)
		}
	}
	timeout(up)
	assertSchema(false)
	if err := up(ctx); err != nil {
		t.Fatal(err)
	}
	assertSchema(true)

	ids := rollbackOwner(ctx, t, pool)
	evalID := uuid.New()
	seedDraft := func() {
		t.Helper()
		mustExec(ctx, t, pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
			issue_digest,base_sha,max_trials,admission_summary,grade_config)
			VALUES ($1,$2,$3,'grade-migration',1,'Fixture','',repeat('b',64),repeat('a',40),1,'{}','{"rubric_version":1}')`,
			evalID, ids.user, ids.repo)
	}
	seedDraft()
	refuseDown := func() {
		t.Helper()
		if err := down(ctx); err == nil || !strings.Contains(err.Error(), "grading configuration or run history remains") {
			t.Fatalf("expected guarded Down refusal: %v", err)
		}
		assertSchema(true)
	}
	refuseDown()
	mustExec(ctx, t, pool, "DELETE FROM evals WHERE id=$1", evalID)
	run := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO runs (id,user_id,repo_id,kind,issue_title,issue_description,status,report_only,harness,finished_at)
		VALUES ($1,$2,$3,'eval_grade','Eval grade','','cancelled',true,'claude',now())`, run, ids.user, ids.repo)
	refuseDown()
	mustExec(ctx, t, pool, "DELETE FROM runs WHERE id=$1", run)
	for _, suffix := range []string{"eval_grade_resolved_model", "eval_grade_provider_protocol", "eval_preferences"} {
		files, err := filepath.Glob("migrations/*_" + suffix + ".sql")
		if err != nil || len(files) != 1 {
			t.Fatalf("grading migration %s: %v %v", suffix, files, err)
		}
		prefix, _, _ := strings.Cut(filepath.Base(files[0]), "_")
		next, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.MigrateTo(ctx, dsn, next); err != nil {
			t.Fatal(err)
		}
		seedDraft()
		if err := store.MigrateDownTo(ctx, dsn, next-1); err == nil || !strings.Contains(err.Error(), "grading configuration or run history remains") {
			t.Fatalf("Down of %s accepted existing reviewer configuration: %v", suffix, err)
		}
		mustExec(ctx, t, pool, "DELETE FROM evals WHERE id=$1", evalID)
		if err := store.MigrateDownTo(ctx, dsn, version); err != nil {
			t.Fatalf("pre-use Down of %s: %v", suffix, err)
		}
		assertSchema(true)
	}
	timeout(down)
	assertSchema(true)
	if err := down(ctx); err != nil {
		t.Fatal(err)
	}
	assertSchema(false)
}
