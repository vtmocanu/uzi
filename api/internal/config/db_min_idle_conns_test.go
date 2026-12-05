package config

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	dsnMinIdleURL4  = "postgres://uzi@db:5432/uzi?sslmode=disable&pool_min_idle_conns=4"
	dsnMinIdleKV4   = "host=db user=uzi password=pw dbname=uzi sslmode=disable pool_min_idle_conns=4"
	dsnMinIdleZero  = "postgres://uzi@db:5432/uzi?sslmode=disable&pool_min_idle_conns=0"
	dsnMinIdleBad   = "postgres://uzi@db:5432/uzi?sslmode=disable&pool_min_idle_conns=abc"
	dsnMinIdleMinus = "postgres://uzi@db:5432/uzi?sslmode=disable&pool_min_idle_conns=-1"
)

type dbMinIdleConnsCase struct {
	name       string
	env        string
	dsn        string
	want       int32
	wantSource string
	wantWarn   int
}

func dbMinIdleConnsCases() []dbMinIdleConnsCase {
	return []dbMinIdleConnsCase{
		{"unset", "", dsnPlain, 2, "default", 0},
		{"env 5", "5", dsnPlain, 5, "env", 0},
		{"env zero disables", "0", dsnPlain, 0, "env", 0},
		{"env beats dsn", "7", dsnMinIdleURL4, 7, "env", 0},
		{"url dsn", "", dsnMinIdleURL4, 4, "dsn", 0},
		{"keyword dsn", "", dsnMinIdleKV4, 4, "dsn", 0},
		// An explicit DSN zero wins over the default 2: it disables the floor.
		{"dsn zero beats default", "", dsnMinIdleZero, 0, "dsn", 0},
		{"env negative falls to default", "-1", dsnPlain, 2, "default", 1},
		{"env junk falls to default", "x", dsnPlain, 2, "default", 1},
		{"env overflow falls to default", "2147483648", dsnPlain, 2, "default", 1},
		{"env negative falls to dsn", "-1", dsnMinIdleURL4, 4, "dsn", 1},
		{"env junk falls to dsn zero", "x", dsnMinIdleZero, 0, "dsn", 1},
		{"malformed dsn param", "", dsnMinIdleBad, -1, "dsn", 0},
		{"negative dsn param", "", dsnMinIdleMinus, -1, "dsn", 0},
	}
}

func TestResolveDBMinIdleConns(t *testing.T) {
	for _, tc := range dbMinIdleConnsCases() {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t, slog.LevelDebug)
			got, src := resolveDBMinIdleConns(tc.env, tc.dsn)
			if got != tc.want || src != tc.wantSource {
				t.Errorf("resolveDBMinIdleConns(%q) = (%d, %q), want (%d, %q)", tc.env, got, src, tc.want, tc.wantSource)
			}
			assertDBMinIdleConnsWarning(t, logs.String(), tc.env, tc.wantWarn)
		})
	}
}

func TestLoadDBMinIdleConns(t *testing.T) {
	for _, tc := range dbMinIdleConnsCases() {
		t.Run(tc.name, func(t *testing.T) {
			setLoadEnv(t, tc.dsn)
			t.Setenv("DB_MIN_IDLE_CONNS", tc.env)
			logs := captureLogs(t, slog.LevelWarn)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load(): %v", err)
			}
			if cfg.DBMinIdleConns != tc.want || cfg.DBMinIdleConnsSource != tc.wantSource {
				t.Errorf("DBMinIdleConns = (%d, %q), want (%d, %q)", cfg.DBMinIdleConns, cfg.DBMinIdleConnsSource, tc.want, tc.wantSource)
			}
			assertDBMinIdleConnsWarning(t, logs.String(), tc.env, tc.wantWarn)
		})
	}
}

func TestLoadDBMinIdleConnsUnparseableDSNDoesNotLeak(t *testing.T) {
	const dsn = "postgres://uzi:zzdsnmarker4418@db:notaport/uzi"
	if _, err := pgconn.ParseConfig(dsn); err == nil {
		t.Fatal("precondition: pgconn.ParseConfig must reject the DSN")
	}
	setLoadEnv(t, dsn)
	t.Setenv("DB_MIN_IDLE_CONNS", "")
	logs := captureLogs(t, slog.LevelDebug)
	if _, err := Load(); err != nil {
		t.Fatalf("Load(): %v", err)
	}
	// Preservation check: only the no-leak property, judged on its own.
	for _, leak := range []string{"zzdsnmarker4418", "notaport", "postgres://"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("log output leaks %q: %s", leak, logs.String())
		}
	}
}

// TestLoadDBMinIdleConnsUnparseableDSNFallsToDefault pins the new fallback separately: a DSN
// pgconn cannot parse yields the default floor.
func TestLoadDBMinIdleConnsUnparseableDSNFallsToDefault(t *testing.T) {
	setLoadEnv(t, "postgres://uzi:zzdsnmarker4418@db:notaport/uzi")
	t.Setenv("DB_MIN_IDLE_CONNS", "")
	captureLogs(t, slog.LevelDebug)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	if cfg.DBMinIdleConns != 2 || cfg.DBMinIdleConnsSource != "default" {
		t.Errorf("DBMinIdleConns = (%d, %q), want (2, \"default\")", cfg.DBMinIdleConns, cfg.DBMinIdleConnsSource)
	}
}

// assertDBMinIdleConnsWarning checks the invalid-value warning by content: a WARN record
// carrying the rejection message and the offending value, exactly wantWarn times, and nothing
// else mentioning DB_MIN_IDLE_CONNS.
func assertDBMinIdleConnsWarning(t *testing.T, log, raw string, wantWarn int) {
	t.Helper()
	const msg = `msg="DB_MIN_IDLE_CONNS is not a non-negative 32-bit integer; ignoring it"`
	want := "level=WARN " + msg + " value=" + raw
	if n := strings.Count(log, want); n != wantWarn {
		t.Errorf("invalid DB_MIN_IDLE_CONNS warnings = %d, want %d (looking for %q); log: %s", n, wantWarn, want, log)
	}
	if n := strings.Count(log, "DB_MIN_IDLE_CONNS"); n != wantWarn {
		t.Errorf("log lines naming DB_MIN_IDLE_CONNS = %d, want %d; log: %s", n, wantWarn, log)
	}
}
