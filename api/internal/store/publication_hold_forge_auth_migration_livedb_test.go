package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4838: the forge-auth-hold migration adds runs.publication_auth_hold_generation and widens the
// run_publication_resume hold_reason CHECK with 'publication_forge_auth_rejected'. Its Down refuses
// while any side row (in any state) carries the reason or any non-terminal run is fenced, and
// otherwise restores the five-value CHECK and drops the column. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres.
func TestPublicationHoldForgeAuthMigrationLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "pub_hold_forge_auth_migration_")
	paths, err := filepath.Glob("migrations/[0-9][0-9][0-9][0-9][0-9]_publication_hold_forge_auth.sql")
	if err != nil || len(paths) != 1 {
		t.Fatalf("find forge-auth-hold migration: paths=%v err=%v", paths, err)
	}
	prefix, _, _ := strings.Cut(filepath.Base(paths[0]), "_")
	version, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateTo(ctx, dsn, version-1); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	columnCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		  WHERE table_name='runs' AND column_name='publication_auth_hold_generation'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	user, conn, repo, worker := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	fenced, other := uuid.New(), uuid.New()
	mustExec(ctx, t, pool, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'x')", user, user.String()+"@example.com")
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
 VALUES($1,$2,'github','https://example.com','bot',1,'x')`, conn, user)
	mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch)
 VALUES($1,$2,1,'example/auth-hold','https://example.com/auth-hold','main')`, repo, conn)
	mustExec(ctx, t, pool, "INSERT INTO workers(id,user_id,name,token_hash,status) VALUES($1,$2,$3,$4,'online')", worker, user, worker.String(), worker[:])
	for i, id := range []uuid.UUID{fenced, other} {
		mustExec(ctx, t, pool, `INSERT INTO runs(id,user_id,repo_id,worker_id,kind,issue_iid,issue_title,issue_description,status,claim_generation)
 VALUES($1,$2,$3,$4,'issue',$5,'auth hold','fixture','running',2)`, id, user, repo, worker, 4838+i)
	}
	// insertSide adds an active side row for run with the API opt-in the row guard requires.
	insertSide := func(run uuid.UUID, reason any) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_config('uzi.publication_resume_api','v1',true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, state, hold_reason)
		  SELECT $1::uuid, 1, 2, $2::uuid, json_build_object('run_id', $1::uuid::text), 'active', $3::text`, run, worker, reason); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	wantCheckViolation := func(err error) {
		t.Helper()
		var pgerr *pgconn.PgError
		if !errors.As(err, &pgerr) || pgerr.Code != "23514" || pgerr.ConstraintName != "run_publication_resume_hold_reason_check" {
			t.Fatalf("err = %v, want the hold_reason CHECK violation", err)
		}
	}

	// Before the migration: no column, and the reason is rejected.
	if columnCount() != 0 {
		t.Fatal("the fence column exists before the migration")
	}
	wantCheckViolation(insertSide(fenced, "publication_forge_auth_rejected"))

	if err := store.MigrateTo(ctx, dsn, version); err != nil {
		t.Fatal(err)
	}
	if columnCount() != 1 {
		t.Fatal("the migration did not add the fence column")
	}
	assertCheckValidated := func(want bool) {
		t.Helper()
		var validated bool
		err := pool.QueryRow(ctx, `SELECT convalidated FROM pg_constraint
			WHERE conrelid = 'run_publication_resume'::regclass
			AND conname = 'run_publication_resume_hold_reason_check'`).Scan(&validated)
		if err != nil || validated != want {
			t.Fatalf("hold CHECK validated=%v, err=%v, want %v", validated, err, want)
		}
	}
	// Validation must not scan the side table while the schema migration holds
	// ACCESS EXCLUSIVE on runs.
	assertCheckValidated(false)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	assertCheckValidated(true)
	var nullable string
	if err := pool.QueryRow(ctx, `SELECT is_nullable FROM information_schema.columns
	  WHERE table_name='runs' AND column_name='publication_auth_hold_generation'`).Scan(&nullable); err != nil || nullable != "YES" {
		t.Fatalf("fence column nullable=%q err=%v, want YES", nullable, err)
	}
	wantCheckViolation(insertSide(other, "not_a_reason"))
	if err := insertSide(fenced, "publication_forge_auth_rejected"); err != nil {
		t.Fatalf("the new reason after the migration: %v", err)
	}

	b, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(b), "-- +goose Down")
	if i < 0 {
		t.Fatal("the migration has no Down block")
	}
	down := string(b)[i+len("-- +goose Down"):]
	runDown := func() error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, down); err != nil {
			return err
		}
		return nil
	}

	// (i) a side row carrying the reason, in any state, refuses the Down.
	if err := runDown(); err == nil || !strings.Contains(err.Error(), "refusing to roll back "+prefix+":") {
		t.Fatalf("Down with an active reason row: %v, want refusal", err)
	}
	// Retire it: history keeps the reason, so the Down still refuses.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('uzi.publication_resume_api','v1',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE run_publication_resume SET state='retired', retired_reason='test' WHERE run_id=$1`, fenced); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := runDown(); err == nil || !strings.Contains(err.Error(), "refusing to roll back "+prefix+":") {
		t.Fatalf("Down with a retired reason row: %v, want refusal", err)
	}

	// (ii) with the side row gone, a live fenced run still refuses.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('uzi.publication_resume_api','v1',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM run_publication_resume WHERE run_id=$1`, fenced); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, pool, `UPDATE runs SET publication_auth_hold_generation = claim_generation WHERE id=$1`, fenced)
	if err := runDown(); err == nil || !strings.Contains(err.Error(), "refusing to roll back "+prefix+":") {
		t.Fatalf("Down with a live fenced run: %v, want refusal", err)
	}
	// A fence below the current generation is lifted, not live, and does not refuse.
	mustExec(ctx, t, pool, `UPDATE runs SET claim_generation = 3 WHERE id=$1`, fenced)
	if err := runDown(); err != nil {
		t.Fatalf("Down with a lifted fence: %v", err)
	}
	// (iii) a terminal fenced run does not refuse; the Down drops the column and narrows the CHECK.
	mustExec(ctx, t, pool, `UPDATE runs SET claim_generation = 2, status='cancelled', finished_at=now() WHERE id=$1`, fenced)
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, down); err != nil {
		t.Fatalf("Down with only a terminal fenced run: %v", err)
	}
	var cols int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
	  WHERE table_name='runs' AND column_name='publication_auth_hold_generation'`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("column after Down: %d %v, want dropped", cols, err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('uzi.publication_resume_api','v1',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT narrow"); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, state, hold_reason)
	  SELECT $1::uuid, 2, 2, $2::uuid, json_build_object('run_id', $1::uuid::text), 'active', 'publication_forge_auth_rejected'`, other, worker)
	wantCheckViolation(err)
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT narrow"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, state, hold_reason)
	  SELECT $1::uuid, 2, 2, $2::uuid, json_build_object('run_id', $1::uuid::text), 'active', 'publication_custodian_unavailable'`, other, worker); err != nil {
		t.Fatalf("the restored CHECK must keep the five original reasons: %v", err)
	}
}
