package store

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// poolTestDSN carries no password: neither test below opens a connection.
const poolTestDSN = "postgres://u@localhost:5432/db?pool_max_conns=3"

// TestWithMaxConnsSetsMaxConns pins that WithMaxConns overrides the parsed pool size, and
// that a non-positive value leaves the parsed value (here the DSN's pool_max_conns) alone.
func TestWithMaxConnsSetsMaxConns(t *testing.T) {
	for _, tc := range []struct {
		n    int32
		want int32
	}{{7, 7}, {0, 3}, {-1, 3}} {
		cfg, err := pgxpool.ParseConfig(poolTestDSN)
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		WithMaxConns(tc.n)(cfg)
		if cfg.MaxConns != tc.want {
			t.Errorf("WithMaxConns(%d): MaxConns = %d, want %d", tc.n, cfg.MaxConns, tc.want)
		}
	}
}

// captureStoreLogs routes slog to a buffer for the test, restoring the default on cleanup.
// Tests using it must not run in parallel.
func captureStoreLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func TestBuildPoolConfigMinIdleConns(t *testing.T) {
	const base = "postgres://u@localhost:5432/db"
	for _, tc := range []struct {
		name    string
		dsn     string
		opts    []PoolOption
		want    int32
		wantErr string
	}{
		{"option sets floor", base, []PoolOption{WithMinIdleConns(2)}, 2, ""},
		{"option zero overrides dsn", base + "?pool_min_idle_conns=3", []PoolOption{WithMinIdleConns(0)}, 0, ""},
		// [preservation] a negative option value keeps the DSN's setting.
		{"negative option keeps dsn", base + "?pool_min_idle_conns=3", []PoolOption{WithMinIdleConns(-1)}, 3, ""},
		// [preservation] an unrelated WithMaxConns does not disturb a DSN floor.
		{"max conns option keeps dsn floor", base + "?pool_max_conns=3&pool_min_idle_conns=5", []PoolOption{WithMaxConns(10)}, 5, ""},
		// [preservation] a malformed DSN value still fails parsing as "create pool".
		{"malformed dsn value", base + "?pool_min_idle_conns=abc", nil, 0, "create pool"},
		// Preservation check: a malformed DSN value still fails even when a valid override is passed.
		{"malformed dsn value with override", base + "?pool_min_idle_conns=abc", []PoolOption{WithMinIdleConns(2)}, 0, "create pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureStoreLogs(t)
			cfg, err := buildPoolConfig(tc.dsn, tc.opts...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("buildPoolConfig error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildPoolConfig: %v", err)
			}
			if cfg.MinIdleConns != tc.want {
				t.Errorf("MinIdleConns = %d, want %d", cfg.MinIdleConns, tc.want)
			}
		})
	}
}

func TestBuildPoolConfigMinIdleConnsClampWarns(t *testing.T) {
	const msg = "db pool min idle conns clamped to max conns"
	t.Run("raw option above max", func(t *testing.T) {
		logs := captureStoreLogs(t)
		cfg, err := buildPoolConfig(poolTestDSN, func(c *pgxpool.Config) { c.MinIdleConns = 5 })
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		if cfg.MinIdleConns != 3 || cfg.MaxConns != 3 {
			t.Errorf("(MinIdleConns, MaxConns) = (%d, %d), want (3, 3)", cfg.MinIdleConns, cfg.MaxConns)
		}
		if n := strings.Count(logs.String(), msg); n != 1 {
			t.Errorf("clamp warnings = %d, want 1; log: %s", n, logs.String())
		}
	})
	t.Run("max option shrinks below dsn floor", func(t *testing.T) {
		logs := captureStoreLogs(t)
		cfg, err := buildPoolConfig("postgres://u@localhost:5432/db?pool_max_conns=10&pool_min_idle_conns=5", WithMaxConns(3))
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		if cfg.MinIdleConns != 3 || cfg.MaxConns != 3 {
			t.Errorf("(MinIdleConns, MaxConns) = (%d, %d), want (3, 3)", cfg.MinIdleConns, cfg.MaxConns)
		}
		if n := strings.Count(logs.String(), msg); n != 1 {
			t.Errorf("clamp warnings = %d, want 1; log: %s", n, logs.String())
		}
	})
	t.Run("floor equal to max is not clamped", func(t *testing.T) {
		logs := captureStoreLogs(t)
		cfg, err := buildPoolConfig(poolTestDSN, WithMinIdleConns(3))
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		if cfg.MinIdleConns != 3 || cfg.MaxConns != 3 {
			t.Errorf("(MinIdleConns, MaxConns) = (%d, %d), want (3, 3)", cfg.MinIdleConns, cfg.MaxConns)
		}
		if n := strings.Count(logs.String(), msg); n != 0 {
			t.Errorf("clamp warnings = %d, want 0; log: %s", n, logs.String())
		}
	})
}

func TestBuildPoolConfigNegativeMinIdleConnsFails(t *testing.T) {
	const dsn = "postgres://u@localhost:5432/db?pool_min_idle_conns=-1"
	_, err := buildPoolConfig(dsn, WithMinIdleConns(2))
	if err == nil {
		t.Fatal("buildPoolConfig accepted pool_min_idle_conns=-1")
	}
	for _, want := range []string{"create pool", "pool_min_idle_conns must be 0 or greater"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	// OpenPool must fail on the parse-time check, not on a dial attempt.
	pool, err := OpenPool(context.Background(), dsn, WithMinIdleConns(2))
	if err == nil {
		pool.Close()
		t.Fatal("OpenPool accepted pool_min_idle_conns=-1")
	}
	for _, want := range []string{"create pool", "pool_min_idle_conns must be 0 or greater"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("OpenPool error = %q, want it to contain %q", err, want)
		}
	}
}

// TestOpenPoolBadDSNFails pins that OpenPool rejects an unparseable DSN value before any
// connection is attempted, wrapping the parse error as "create pool".
func TestOpenPoolBadDSNFails(t *testing.T) {
	pool, err := OpenPool(context.Background(), "postgres://u@localhost:5432/db?statement_cache_capacity=notanumber")
	if err == nil {
		pool.Close()
		t.Fatal("OpenPool accepted statement_cache_capacity=notanumber")
	}
	if !strings.Contains(err.Error(), "create pool") {
		t.Errorf("OpenPool error = %q, want it to contain \"create pool\"", err)
	}
}
