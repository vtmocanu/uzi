package store_test

import (
	"os"
	"strings"
	"testing"
)

// The client_ref unique index scans run_user_inputs, so it must build concurrently outside the
// transaction that adds the column, and rebuild from a drop on retry.
func TestClientRefIndexHasOnlineMigration(t *testing.T) {
	columns, err := os.ReadFile("migrations/00566_slack_modals.sql")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(columns), "CREATE UNIQUE INDEX") {
		t.Fatal("the column-add migration builds the index; move its scan to the concurrent migration")
	}
	b, err := os.ReadFile("migrations/00567_run_user_inputs_client_ref_idx.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.HasPrefix(s, "-- +goose NO TRANSACTION\n") || strings.Contains(s, "ALTER TABLE") {
		t.Fatal("the client_ref index must build outside a table-alter transaction")
	}
	up, down, ok := strings.Cut(s, "-- +goose Down")
	drop := "DROP INDEX CONCURRENTLY IF EXISTS run_user_inputs_client_ref_key;"
	create := "CREATE UNIQUE INDEX CONCURRENTLY run_user_inputs_client_ref_key"
	if !ok || !strings.Contains(up, drop) || !strings.Contains(up, create) || strings.Index(up, drop) >= strings.Index(up, create) ||
		!strings.Contains(up, "WHERE client_ref IS NOT NULL") || !strings.Contains(down, drop) {
		t.Fatal("online index must drop/rebuild on retry, stay partial, and drop concurrently on Down")
	}
}

func TestClientRefIndexCatalogLiveDB(t *testing.T) {
	ctx, pool, _ := productLiveDB(t)
	var valid, unique bool
	if err := pool.QueryRow(ctx, `SELECT indisvalid, indisunique FROM pg_index
	  WHERE indexrelid = 'run_user_inputs_client_ref_key'::regclass`).Scan(&valid, &unique); err != nil || !valid || !unique {
		t.Fatalf("client_ref index valid=%t unique=%t: %v", valid, unique, err)
	}
}
