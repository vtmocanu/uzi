package store_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// TestServerSideRejectFanoutsRollbackLiveDB: the 00587 Down refuses while a server-side reject
// fan-out marker (#4868) remains, leaves the table and Goose history untouched, then succeeds once the
// marker is gone and Up applies again.
func TestServerSideRejectFanoutsRollbackLiveDB(t *testing.T) {
	ctx, dsn := standIsolatedDB(t, "reject_fanout_down_")
	if err := store.MigrateTo(ctx, dsn, 587); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	userID, runID := uuid.New(), uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO users (id, email, password_hash, vault_mode) VALUES ($1, $2, 'x', 'unprotected')`,
		userID, "fanout-down-"+userID.String()+"@e2e")
	mustExec(ctx, t, pool, `INSERT INTO runs (id, user_id, issue_title, issue_description, status, kind)
		VALUES ($1, $2, 't', 'd', 'failed', 'chat')`, runID, userID)
	mustExec(ctx, t, pool, `INSERT INTO server_side_reject_fanouts (run_id) VALUES ($1)`, runID)

	err = store.MigrateDownTo(ctx, dsn, 586)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "refusing to roll back 00587: unreplayed server-side reject fan-outs remain" {
		t.Fatalf("Down with a marker present = %v, want the named refusal", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('server_side_reject_fanouts') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Fatalf("refused Down dropped the table: exists=%v err=%v", exists, err)
	}
	var applied bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 587 AND is_applied)`).Scan(&applied); err != nil || !applied {
		t.Fatalf("refused Down left 00587 unapplied: applied=%v err=%v", applied, err)
	}

	mustExec(ctx, t, pool, `DELETE FROM server_side_reject_fanouts WHERE run_id = $1`, runID)
	if err := store.MigrateDownTo(ctx, dsn, 586); err != nil {
		t.Fatalf("Down with no marker: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT to_regclass('server_side_reject_fanouts') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("Down kept the table: exists=%v err=%v", exists, err)
	}
	if err := store.MigrateTo(ctx, dsn, 587); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT to_regclass('server_side_reject_fanouts') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Fatalf("re-applied Up has no table: exists=%v err=%v", exists, err)
	}
}
