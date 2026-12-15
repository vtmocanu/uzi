package store_test

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const promptUnverifiedOrigin = "prompt_publication_unverified"

//go:embed migrations/00618_prompt_publication_unverified.sql
var promptUnverifiedMigrationSQL string

type promptUnverifiedFixture struct {
	ctx   context.Context
	dsn   string
	pool  *pgxpool.Pool
	owner uuid.UUID
	repo  uuid.UUID
}

// newPromptUnverifiedFixture stands an isolated DB at version `version` with one user and repo.
func newPromptUnverifiedFixture(t *testing.T, version int64) *promptUnverifiedFixture {
	t.Helper()
	ctx, dsn := standIsolatedDB(t, "prompt_unverified_migration_")
	if err := store.MigrateTo(ctx, dsn, version); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
	mustExec(ctx, t, pool, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'x')", owner, owner.String()+"@example.com")
	mustExec(ctx, t, pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext) VALUES($1,$2,'github','https://example.com','bot',1,'x')`, conn, owner)
	mustExec(ctx, t, pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch) VALUES($1,$2,1,'example/pub','https://example.com/pub','main')`, repo, conn)
	return &promptUnverifiedFixture{ctx: ctx, dsn: dsn, pool: pool, owner: owner, repo: repo}
}

const promptUnverifiedInsertSQL = `INSERT INTO runs(id,user_id,repo_id,issue_iid,issue_title,issue_description,status,fail_origin) VALUES($1,$2,$3,1,'t','d','failed',$4)`

func (f *promptUnverifiedFixture) insertSQL(id uuid.UUID, origin any) (string, []any) {
	return promptUnverifiedInsertSQL, []any{id, f.owner, f.repo, origin}
}

// extraConn opens a dedicated connection that is closed in t.Cleanup.
func (f *promptUnverifiedFixture) extraConn(t *testing.T) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(f.ctx, f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func requirePgCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("want SQLSTATE %s, got %v", code, err)
	}
}

// promptUnverifiedDownStatements returns the Down section's statements of the embedded
// 00618 file, comments stripped, one per element.
func promptUnverifiedDownStatements(t *testing.T) []string {
	t.Helper()
	_, down, ok := strings.Cut(promptUnverifiedMigrationSQL, "-- +goose Down")
	if !ok {
		t.Fatal("00618 has no Down section")
	}
	var kept []string
	for _, line := range strings.Split(down, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept = append(kept, line)
	}
	var out []string
	for _, stmt := range strings.Split(strings.Join(kept, "\n"), ";") {
		if s := strings.TrimSpace(stmt); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func countOrigin(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE fail_origin=$1`, promptUnverifiedOrigin).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func gooseState(ctx context.Context, t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(v) ORDER BY id)::text FROM goose_db_version v`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPromptPublicationUnverifiedMigrationLifecycleLiveDB(t *testing.T) {
	f := newPromptUnverifiedFixture(t, 617)
	q, a := f.insertSQL(uuid.New(), promptUnverifiedOrigin)
	_, err := f.pool.Exec(f.ctx, q, a...)
	requirePgCode(t, err, "23514")
	if err := store.MigrateTo(f.ctx, f.dsn, 618); err != nil {
		t.Fatal(err)
	}
	mustExec(f.ctx, t, f.pool, q, a...)
	if n := countOrigin(f.ctx, t, f.pool); n != 1 {
		t.Fatalf("origin rows after Up = %d, want 1", n)
	}
}

// TestPromptPublicationUnverifiedDownWindowWriterLiveDB runs the Down statements one by one
// and proves a concurrent writer cannot store the removed origin between the remap and the
// constraint swap: the table lock taken first refuses it with 55P03.
func TestPromptPublicationUnverifiedDownWindowWriterLiveDB(t *testing.T) {
	f := newPromptUnverifiedFixture(t, 618)
	held, writer := uuid.New(), uuid.New()
	mustExec(f.ctx, t, f.pool, promptUnverifiedInsertSQL, held, f.owner, f.repo, promptUnverifiedOrigin)
	mustExec(f.ctx, t, f.pool, promptUnverifiedInsertSQL, writer, f.owner, f.repo, "agent_failure")

	wc := f.extraConn(t)
	if _, err := wc.Exec(f.ctx, `SET lock_timeout='500ms'`); err != nil {
		t.Fatal(err)
	}

	stmts := promptUnverifiedDownStatements(t)
	updIdx, lockIdx := -1, -1
	for i, s := range stmts {
		switch {
		case strings.HasPrefix(s, "UPDATE runs SET fail_origin"):
			updIdx = i
		case s == "LOCK TABLE runs IN ACCESS EXCLUSIVE MODE":
			lockIdx = i
		}
	}
	if updIdx < 0 || lockIdx < 0 || lockIdx > updIdx {
		t.Fatalf("00618 Down: want LOCK TABLE runs IN ACCESS EXCLUSIVE MODE before the remap UPDATE, got lock=%d update=%d", lockIdx, updIdx)
	}
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	for _, s := range stmts[:updIdx+1] {
		if _, err := tx.Exec(f.ctx, s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	// The window: remap done, constraint not yet swapped. The writer's row was not touched
	// by the remap, so only the table lock can refuse it.
	_, err = wc.Exec(f.ctx, `UPDATE runs SET fail_origin=$2 WHERE id=$1`, writer, promptUnverifiedOrigin)
	requirePgCode(t, err, "55P03")
	q, a := f.insertSQL(uuid.New(), promptUnverifiedOrigin)
	_, err = wc.Exec(f.ctx, q, a...)
	requirePgCode(t, err, "55P03")

	for _, s := range stmts[updIdx+1:] {
		if _, err := tx.Exec(f.ctx, s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	// The writer's retry meets the restored constraint.
	_, err = wc.Exec(f.ctx, `UPDATE runs SET fail_origin=$2 WHERE id=$1`, writer, promptUnverifiedOrigin)
	requirePgCode(t, err, "23514")
	if n := countOrigin(f.ctx, t, f.pool); n != 0 {
		t.Fatalf("%d rows still hold the removed origin", n)
	}
	var got string
	if err := f.pool.QueryRow(f.ctx, `SELECT fail_origin FROM runs WHERE id=$1`, held).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "agent_failure" {
		t.Fatalf("remapped origin = %q, want agent_failure", got)
	}
}

// TestPromptPublicationUnverifiedDownBoundedTimeoutLiveDB: a writer holding an uncommitted
// row blocks the Down's table lock; the Down fails with 55P03 within lock_timeout and
// changes nothing, then succeeds once the writer commits.
func TestPromptPublicationUnverifiedDownBoundedTimeoutLiveDB(t *testing.T) {
	f := newPromptUnverifiedFixture(t, 618)
	committed, pending := uuid.New(), uuid.New()
	mustExec(f.ctx, t, f.pool, promptUnverifiedInsertSQL, committed, f.owner, f.repo, promptUnverifiedOrigin)

	bc := f.extraConn(t)
	btx, err := bc.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = btx.Rollback(context.Background()) })
	if _, err := btx.Exec(f.ctx, promptUnverifiedInsertSQL, pending, f.owner, f.repo, promptUnverifiedOrigin); err != nil {
		t.Fatal(err)
	}

	before := gooseState(f.ctx, t, f.pool)
	start := time.Now()
	err = store.MigrateDownTo(f.ctx, f.dsn, 617)
	requirePgCode(t, err, "55P03")
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("Down took %v, want it bounded by lock_timeout", d)
	}
	if gooseState(f.ctx, t, f.pool) != before {
		t.Fatal("refused Down changed the goose history")
	}
	if n := countOrigin(f.ctx, t, f.pool); n != 1 {
		t.Fatalf("committed origin rows after refused Down = %d, want 1 (no remap)", n)
	}

	if err := btx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateDownTo(f.ctx, f.dsn, 617); err != nil {
		t.Fatalf("Down after the writer committed: %v", err)
	}
	var got string
	if err := f.pool.QueryRow(f.ctx, `SELECT fail_origin FROM runs WHERE id=$1`, pending).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "agent_failure" {
		t.Fatalf("late-committed row origin = %q, want agent_failure", got)
	}
	q, a := f.insertSQL(uuid.New(), promptUnverifiedOrigin)
	_, err = f.pool.Exec(f.ctx, q, a...)
	requirePgCode(t, err, "23514")
}
