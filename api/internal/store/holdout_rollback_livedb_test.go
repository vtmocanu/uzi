package store_test

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Use the production SQL and match by suffix so a landing-time renumber is harmless.
//
//go:embed migrations/*_eval_holdout_provision.sql
var holdoutRollbackMigration embed.FS

func TestHoldoutProvisionRollbackLiveDB(t *testing.T) {
	base, dsn := standIsolatedDB(t, "holdout_down_")
	ctx, cancel := context.WithTimeout(base, 20*time.Second)
	defer cancel()

	files, err := fs.Glob(holdoutRollbackMigration, "migrations/*_eval_holdout_provision.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("find holdout provision migration: matches=%v err=%v", files, err)
	}
	body, err := holdoutRollbackMigration.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	up, down, found := strings.Cut(string(body), "-- +goose Down\n")
	if !found || strings.TrimSpace(down) == "" {
		t.Fatal("holdout provision migration has no Down SQL")
	}

	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	mustExec(ctx, t, pool, "CREATE SCHEMA holdout_rollback")

	begin := func(t *testing.T, conn *pgx.Conn) pgx.Tx {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(base) })
		if _, err := tx.Exec(ctx, "SET LOCAL search_path = holdout_rollback"); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	a, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	b, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()

	if err := pgx.BeginFunc(ctx, a.Conn(), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			SET LOCAL search_path = holdout_rollback;
			CREATE TABLE eval_holdout_attempts (id uuid PRIMARY KEY, deadline_at timestamptz NOT NULL, state text NOT NULL);
			INSERT INTO eval_holdout_attempts VALUES ('00000000-0000-0000-0000-000000000001', now(), 'active');
		`+up)
		return err
	}); err != nil {
		t.Fatalf("create rollback fixture: %v", err)
	}

	t.Run("attempt_lock_precedes_provision_lock", func(t *testing.T) {
		stop := begin(t, a.Conn())
		var attemptID string
		if err := stop.QueryRow(ctx, "SELECT id::text FROM eval_holdout_attempts FOR UPDATE").Scan(&attemptID); err != nil {
			t.Fatal(err)
		}
		migration := begin(t, b.Conn())
		waitCtx, cancelWait := context.WithTimeout(ctx, 4*time.Second)
		defer cancelWait()

		aPID, bPID := a.Conn().PgConn().PID(), b.Conn().PgConn().PID()
		done := make(chan struct{})
		var downErr error
		go func() {
			defer close(done)
			_, downErr = migration.Exec(ctx, down)
		}()
		defer func() {
			_ = stop.Rollback(base)
			<-done
		}()

		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var blocked bool
			if err := stop.QueryRow(waitCtx, "SELECT $1::int = ANY(pg_blocking_pids($2::int))", aPID, bPID).Scan(&blocked); err != nil {
				t.Fatalf("observe Down waiting on Stop: %v", err)
			}
			if blocked {
				break
			}
			select {
			case <-done:
				t.Fatalf("Down returned before waiting on Stop: %v", downErr)
			case <-waitCtx.Done():
				t.Fatalf("Down never waited on Stop: %v", waitCtx.Err())
			case <-ticker.C:
			}
		}

		// Stop writes provision state after locking the attempt. NOWAIT makes the
		// reversed lock order fail immediately while Down is still blocked.
		if _, err := stop.Exec(ctx, "LOCK TABLE eval_holdout_provisions IN ROW EXCLUSIVE MODE NOWAIT"); err != nil {
			t.Fatalf("Stop could not acquire provision write lock while Down waited on attempt: %v", err)
		}
		if err := stop.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		<-done
		if downErr != nil {
			t.Fatalf("Down with no pending teardown: %v", downErr)
		}
		if err := migration.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("refuses_pending_teardown", func(t *testing.T) {
		pending := begin(t, a.Conn())
		if _, err := pending.Exec(ctx, `
			INSERT INTO eval_holdout_provisions (attempt_id, namespace, stopping)
			VALUES ('00000000-0000-0000-0000-000000000001', '', true)
		`); err != nil {
			t.Fatal(err)
		}
		if err := pending.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		migration := begin(t, b.Conn())
		_, err := migration.Exec(ctx, down)
		var pgErr *pgconn.PgError
		const refusal = "cannot remove holdout provision state while teardown is pending"
		if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != refusal {
			t.Fatalf("Down with pending teardown = %v, want P0001 %q", err, refusal)
		}
	})
}
