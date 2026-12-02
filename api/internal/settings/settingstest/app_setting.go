package settingstest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Set installs a setting for a serial LiveDB fixture and restores the original
// row or its absence. Earlier fixtures can clear app_settings via TRUNCATE users CASCADE.
func Set(t *testing.T, pool *pgxpool.Pool, key, value string) {
	t.Helper()
	var previous string
	var updatedAt time.Time
	var updatedBy pgtype.UUID
	err := pool.QueryRow(t.Context(), `SELECT value, updated_at, updated_by FROM app_settings WHERE key=$1`, key).
		Scan(&previous, &updatedAt, &updatedBy)
	switch {
	case err == nil:
		t.Cleanup(func() {
			exec(t, context.Background(), pool, `INSERT INTO app_settings (key,value,updated_at,updated_by) VALUES ($1,$2,$3,$4)
				ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value,updated_at=EXCLUDED.updated_at,updated_by=EXCLUDED.updated_by`,
				key, previous, updatedAt, updatedBy)
		})
	case errors.Is(err, pgx.ErrNoRows):
		t.Cleanup(func() {
			exec(t, context.Background(), pool, `DELETE FROM app_settings WHERE key=$1`, key)
		})
	default:
		t.Fatal(err)
	}
	exec(t, t.Context(), pool, `INSERT INTO app_settings (key,value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, key, value)
}

func exec(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}
