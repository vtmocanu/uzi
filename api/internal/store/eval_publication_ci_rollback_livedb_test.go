package store_test

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	evalCIRollbackMessage = "refusing to roll back 00583: eval publication CI evidence remains"
	evalCIWriteDrift      = "UPDATE eval_publications SET ci_base_drift = true"
	evalCIWritePR         = "UPDATE eval_trial_checks SET observed_pr_id = 42"
)

func evalCIRollbackFixture(t *testing.T) (context.Context, string, *pgxpool.Pool) {
	t.Helper()
	ctx, dsn := standIsolatedDB(t, "eval_ci_down_")
	if err := store.MigrateTo(ctx, dsn, 582); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// Publication custody can outlive its eval and trial. Seed the custody and
	// its check directly so the fixture works on the historical schema.
	evalID := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO eval_publications (
		eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision,
		policy_revision, forge_origin, forge_project_id, artifact_receipt_id,
		artifact_digest, base_sha, original_head_sha, tree_sha, neutral_sha,
		source_ref, target_ref, review_lifetime_seconds, slot
	) VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(),
		gen_random_uuid(), 1, 0, 'https://github.com', 1, gen_random_uuid(),
		repeat('a',64), repeat('b',40), repeat('c',40), repeat('d',40), repeat('e',40),
		'refs/heads/uzi/eval/' || $1::uuid::text || '/' || repeat('f',32),
		'refs/heads/main', 604800, 1)`, evalID)
	mustExec(ctx, t, pool, `INSERT INTO eval_trial_checks
		(publication_id, app_id, check_name, state, observed_pr_number)
		SELECT id, 1, 'build', 'passed', 17 FROM eval_publications`)
	return ctx, dsn, pool
}

func evalCIApply(t *testing.T, ctx context.Context, dsn string) {
	t.Helper()
	if err := store.MigrateTo(ctx, dsn, 583); err != nil {
		t.Fatal(err)
	}
}

func evalCIRollbackSnapshot(t *testing.T, ctx context.Context, db store.DBTX) string {
	t.Helper()
	var snapshot string
	// Full rows detect lost data and dropped columns. Include the poll index
	// and the entire Goose history to detect a partial rollback.
	if err := db.QueryRow(ctx, `SELECT jsonb_build_object(
		'publications', (SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM eval_publications p),
		'checks', (SELECT jsonb_agg(to_jsonb(c) ORDER BY publication_id, app_id, check_name) FROM eval_trial_checks c),
		'poll_index', pg_get_indexdef(to_regclass('eval_publications_ci_due_idx')),
		'versions', (SELECT jsonb_agg(to_jsonb(v) ORDER BY id) FROM goose_db_version v)
	)::text`).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func requireEvalCIRollbackRefusal(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != evalCIRollbackMessage {
		t.Fatalf("wrong 00583 Down result: %v", err)
	}
}

func TestEvalPublicationCIRollbackCleanLiveDB(t *testing.T) {
	ctx, dsn, pool := evalCIRollbackFixture(t)
	before := evalCIRollbackSnapshot(t, ctx, pool)
	evalCIApply(t, ctx, dsn)
	mustExec(ctx, t, pool, `UPDATE eval_publications SET ci_poll_count = 3,
		ci_deadline_at = now(), ci_next_poll_at = now(), ci_last_polled_at = now()`)
	if err := store.MigrateDownTo(ctx, dsn, 582); err != nil {
		t.Fatal(err)
	}
	if evalCIRollbackSnapshot(t, ctx, pool) != before {
		t.Fatal("clean Down did not restore 00582 rows, index state and Goose history")
	}
}

func TestEvalPublicationCIRollbackRefusesEvidenceLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write string
	}{
		{"pr_id", evalCIWritePR},
		{"source_repository", "UPDATE eval_trial_checks SET observed_source_repository_id = 13"},
		{"target_repository", "UPDATE eval_trial_checks SET observed_target_repository_id = 27"},
		{"source_ref", "UPDATE eval_trial_checks SET observed_source_ref = 'refs/heads/source'"},
		{"base_drift", evalCIWriteDrift},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dsn, pool := evalCIRollbackFixture(t)
			evalCIApply(t, ctx, dsn)
			mustExec(ctx, t, pool, tc.write)
			before := evalCIRollbackSnapshot(t, ctx, pool)
			requireEvalCIRollbackRefusal(t, store.MigrateDownTo(ctx, dsn, 582))
			if evalCIRollbackSnapshot(t, ctx, pool) != before {
				t.Fatal("refused Down changed evidence, poll index or Goose history")
			}
		})
	}
}

func TestEvalPublicationCIRollbackWaitsForWriterLiveDB(t *testing.T) {
	for _, tc := range []struct {
		table string
		write string
	}{
		{"eval_publications", evalCIWriteDrift},
		{"eval_trial_checks", evalCIWritePR},
	} {
		t.Run(tc.table, func(t *testing.T) {
			ctx, dsn, pool := evalCIRollbackFixture(t)
			evalCIApply(t, ctx, dsn)
			bounded, cancel := context.WithTimeout(ctx, 12*time.Second)
			defer cancel()

			writer, err := pool.Begin(bounded)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback(ctx) }()
			mustExecTx(bounded, t, writer, tc.write)
			// Release the snapshot's read locks so the writer blocks Down
			// only on the table it updated.
			snapshotTx, err := writer.Begin(bounded)
			if err != nil {
				t.Fatal(err)
			}
			before := evalCIRollbackSnapshot(t, bounded, snapshotTx)
			if err := snapshotTx.Rollback(bounded); err != nil {
				t.Fatal(err)
			}
			writerPID := writer.Conn().PgConn().PID()

			migrationURL, err := url.Parse(dsn)
			if err != nil {
				t.Fatal(err)
			}
			marker := "eval_ci_down_" + uuid.NewString()
			query := migrationURL.Query()
			query.Set("application_name", marker)
			migrationURL.RawQuery = query.Encode()

			result := make(chan error, 1)
			go func() { result <- store.MigrateDownTo(bounded, migrationURL.String(), 582) }()
			joined := false
			defer func() {
				if !joined {
					cancel()
					_ = writer.Rollback(ctx)
					if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
						t.Logf("migration result during cleanup: %v", err)
					}
				}
			}()

			deadline := time.NewTimer(4 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var waiting bool
				err := pool.QueryRow(bounded, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity a JOIN pg_locks l ON l.pid = a.pid
					WHERE a.application_name = $1 AND $2::bigint = ANY(pg_blocking_pids(a.pid))
						AND l.relation = $3::text::regclass AND l.mode = 'AccessExclusiveLock' AND NOT l.granted
						AND ($3 = 'eval_publications' OR EXISTS (
							SELECT 1 FROM pg_locks parent WHERE parent.pid = a.pid
								AND parent.relation = 'eval_publications'::regclass
								AND parent.mode = 'AccessExclusiveLock' AND parent.granted))
				)`, marker, int64(writerPID), tc.table).Scan(&waiting)
				if err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-result:
					joined = true
					t.Fatalf("Down returned before writer committed: %v", err)
				case <-deadline.C:
					t.Fatalf("Down never waited for writer PID %d on %s in publication-first lock order", writerPID, tc.table)
				case <-tick.C:
				}
			}

			if err := writer.Commit(bounded); err != nil {
				t.Fatal(err)
			}
			err = <-result
			joined = true
			requireEvalCIRollbackRefusal(t, err)
			if evalCIRollbackSnapshot(t, ctx, pool) != before {
				t.Fatal("refused Down changed committed writer data, poll index or Goose history")
			}
		})
	}
}

func TestEvalPublicationPolicyChecksLockTimeoutLiveDB(t *testing.T) {
	for _, step := range []struct {
		name string
		from int64
		run  func(context.Context, string) error
	}{
		{"up", 583, func(ctx context.Context, dsn string) error { return store.MigrateTo(ctx, dsn, 584) }},
		{"down", 584, func(ctx context.Context, dsn string) error { return store.MigrateDownTo(ctx, dsn, 583) }},
	} {
		t.Run(step.name, func(t *testing.T) {
			ctx, dsn, pool := evalCIRollbackFixture(t)
			if err := store.MigrateTo(ctx, dsn, step.from); err != nil {
				t.Fatal(err)
			}
			lock, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Rollback(ctx) }()
			mustExecTx(ctx, t, lock, "LOCK TABLE eval_publication_policies IN ACCESS SHARE MODE")
			bounded, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			err = step.run(bounded, dsn)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("expected PostgreSQL lock timeout before the caller deadline, got %v", err)
			}
			if err := lock.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := step.run(ctx, dsn); err != nil {
				t.Fatalf("uncontended migration retry: %v", err)
			}
		})
	}
}
