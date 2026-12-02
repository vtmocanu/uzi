package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PoolOption adjusts the parsed pool config before the pool is created.
type PoolOption func(*pgxpool.Config)

// WithQueryTracer installs t as the pgx query tracer on every pooled connection.
func WithQueryTracer(t pgx.QueryTracer) PoolOption {
	return func(cfg *pgxpool.Config) { cfg.ConnConfig.Tracer = t }
}

// WithMaxConns sets the pool's maximum connection count to n. A non-positive n leaves the
// parsed value (the DSN's pool_max_conns, else pgx's max(4, NumCPU) default) unchanged.
func WithMaxConns(n int32) PoolOption {
	return func(cfg *pgxpool.Config) {
		if n > 0 {
			cfg.MaxConns = n
		}
	}
}

// WithMinIdleConns sets the pool's idle floor (pgx MinIdleConns) to n; 0 disables it. A negative
// n leaves the parsed value (the DSN's pool_min_idle_conns, else pgx's default of 0) unchanged.
// buildPoolConfig clamps the result to MaxConns.
func WithMinIdleConns(n int32) PoolOption {
	return func(cfg *pgxpool.Config) {
		if n >= 0 {
			cfg.MinIdleConns = n
		}
	}
}

// parsePoolConfig parses dsn with pgxpool.ParseConfig and rejects a negative
// pool_min_idle_conns, which pgx accepts but would silently behave as no floor. The error
// carries no DSN text.
func parsePoolConfig(dsn string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if cfg.MinIdleConns < 0 {
		return nil, errors.New("pool_min_idle_conns must be 0 or greater")
	}
	return cfg, nil
}

// buildPoolConfig parses dsn, applies opts, then clamps MinIdleConns to MaxConns (warning once
// when it clamps), since an idle floor above the pool size can never be met.
func buildPoolConfig(dsn string, opts ...PoolOption) (*pgxpool.Config, error) {
	cfg, err := parsePoolConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.MinIdleConns > cfg.MaxConns {
		slog.Warn("db pool min idle conns clamped to max conns",
			"requested", cfg.MinIdleConns, "max_conns", cfg.MaxConns)
		cfg.MinIdleConns = cfg.MaxConns
	}
	return cfg, nil
}

// OpenPool creates a pgx connection pool and verifies connectivity.
func OpenPool(ctx context.Context, dsn string, opts ...PoolOption) (*pgxpool.Pool, error) {
	cfg, err := buildPoolConfig(dsn, opts...)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}
