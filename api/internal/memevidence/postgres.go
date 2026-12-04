//go:build brokermemevidence

package memevidence

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultPGImage is the Postgres the repository's own LiveDB runner uses (e2e/run-store-it.sh).
const DefaultPGImage = "postgres:18.7"

// DefaultPGName is the Postgres container's name. It is in the cdr-4910- namespace the evidence
// work reserves for its database, and it is the only container this file ever starts or removes
// besides the bme- measurement containers.
const DefaultPGName = "cdr-4910-bme-pg"

// pgInitDone is the line the image's entrypoint logs when the init scripts (here: the throwaway
// database marker) have run and the final server is about to start. A readiness check on the
// socket alone can pass on the entrypoint's temporary server, which is why the log line is also
// required (the same trap e2e/run-store-it.sh documents).
const pgInitDone = "PostgreSQL init process complete"

// PGConfig configures the Postgres container of a run.
type PGConfig struct {
	// Image defaults to DefaultPGImage, Name to DefaultPGName.
	Image, Name string
	// Marker is the path of e2e/test-database-marker.sql, mounted read-only at
	// /docker-entrypoint-initdb.d/10-uzi-test-database-marker.sql exactly as the repository's LiveDB
	// runner mounts it, so the template database (and every copy of it) carries the throwaway marker.
	// Required when a case needs Postgres.
	Marker string
	// ReadyTimeout bounds the wait for readiness (default 3 minutes).
	ReadyTimeout time.Duration
}

// pgServer is the running container: it lives outside every measurement container, on the host
// network, with no memory limit of its own, so none of its memory is in any measured cgroup.
type pgServer struct {
	d        *Driver
	name     string
	image    string
	port     int
	password string
	version  string
}

// pgCase is one case's database: a copy of the migrated template.
type pgCase struct {
	s    *pgServer
	name string
	dsn  string
}

var reDBName = regexp.MustCompile(`[^a-z0-9_]+`)

// startPostgres starts the container, waits until it is ready, and migrates the template database
// ("uzi", the one the entrypoint creates and the marker script initialises) with the test binary
// bin, run on the host in its migrate role.
func (d *Driver) startPostgres(ctx context.Context, bin string) (*pgServer, error) {
	cfg := d.PG
	if cfg.Image == "" {
		cfg.Image = DefaultPGImage
	}
	if cfg.Name == "" {
		cfg.Name = DefaultPGName
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = 3 * time.Minute
	}
	if !strings.HasPrefix(cfg.Name, "cdr-4910-") {
		return nil, fmt.Errorf("refusing a Postgres container name outside the cdr-4910- namespace: %s", cfg.Name)
	}
	if cfg.Marker == "" {
		return nil, errors.New("the throwaway-database marker path is required (e2e/test-database-marker.sql)")
	}
	marker, err := filepath.Abs(cfg.Marker)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(marker); err != nil {
		return nil, fmt.Errorf("marker: %w", err)
	}
	if strings.ContainsAny(marker, ",") {
		return nil, fmt.Errorf("refusing a marker path with a comma: %s", marker)
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	s := &pgServer{d: d, name: cfg.Name, image: cfg.Image, password: hex.EncodeToString(raw[:])}
	if s.port, err = freePort(); err != nil {
		return nil, err
	}
	if err := d.docker(ctx, nil, nil, "image", "inspect", s.image); err != nil {
		d.Log("pulling %s", s.image)
		if err := d.docker(ctx, nil, os.Stderr, "pull", "--quiet", s.image); err != nil {
			return nil, fmt.Errorf("image %s is not available: %w", s.image, err)
		}
	}
	// Only the exact name is ever removed.
	_ = d.docker(ctx, nil, nil, "rm", "-f", "-v", s.name)
	args := []string{
		"run", "-d", "--name", s.name, "--network", "host",
		"-e", "POSTGRES_USER=uzi", "-e", "POSTGRES_DB=uzi", "-e", "POSTGRES_PASSWORD=" + s.password,
		"-e", "PGPORT=" + strconv.Itoa(s.port),
		"--mount", "type=bind,source=" + marker + ",target=/docker-entrypoint-initdb.d/10-uzi-test-database-marker.sql,readonly",
		s.image, "-c", "listen_addresses=127.0.0.1", "-c", "max_connections=200",
	}
	if err := d.docker(ctx, nil, os.Stderr, args...); err != nil {
		return nil, fmt.Errorf("docker run %s: %w", s.name, err)
	}
	ok := false
	defer func() {
		if !ok {
			s.stop()
		}
	}()
	if err := s.waitReady(ctx, cfg.ReadyTimeout); err != nil {
		return nil, err
	}
	if s.version, err = s.psql(ctx, "uzi", "show server_version"); err != nil {
		return nil, fmt.Errorf("server version: %w", err)
	}
	// The template: the tree's own migrations, applied by its own test binary on the host.
	cmd := exec.CommandContext(ctx, bin, "-test.run", "^TestBrokerMemEvidence$", "-test.count=1", "-test.v", "-test.timeout=15m")
	cmd.Env = append(os.Environ(), EnvEnable+"=1", EnvRole+"="+RoleMigrate, EnvDatabaseURL+"="+s.dsn("uzi"))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	t0 := time.Now()
	if err := cmd.Run(); err != nil || !strings.Contains(out.String(), MigratedMarker) {
		return nil, fmt.Errorf("migrate the template database with %s: %v\n%s", bin, err, tailString(out.String(), 4<<10))
	}
	d.Log("postgres %s: %s at 127.0.0.1:%d (outside every measured cgroup), template database migrated by %s in %s",
		s.name, s.version, s.port, filepath.Base(bin), time.Since(t0).Round(time.Millisecond))
	ok = true
	return s, nil
}

func (s *pgServer) dsn(db string) string {
	return fmt.Sprintf("postgres://uzi:%s@127.0.0.1:%d/%s?sslmode=disable", s.password, s.port, db)
}

func (s *pgServer) waitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var logs bytes.Buffer
		_ = s.d.docker(ctx, &logs, &logs, "logs", s.name)
		if strings.Contains(logs.String(), pgInitDone) {
			// -h 127.0.0.1 is load-bearing: the entrypoint's temporary server listens on its socket only.
			if err := s.d.docker(ctx, nil, nil, "exec", s.name, "pg_isready", "-h", "127.0.0.1", "-p", strconv.Itoa(s.port), "-U", "uzi", "-d", "uzi"); err == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	var logs bytes.Buffer
	_ = s.d.docker(ctx, &logs, &logs, "logs", "--tail", "40", s.name)
	return fmt.Errorf("postgres %s not ready within %s (log tail: %s)", s.name, timeout, tailString(logs.String(), 2<<10))
}

// psql runs one statement against db in the container and returns its trimmed output.
func (s *pgServer) psql(ctx context.Context, db, sql string) (string, error) {
	var out, errb bytes.Buffer
	args := []string{"exec", "-e", "PGPASSWORD=" + s.password, s.name, "psql", "-h", "127.0.0.1", "-p", strconv.Itoa(s.port),
		"-U", "uzi", "-d", db, "-v", "ON_ERROR_STOP=1", "-qAt", "-c", sql}
	if err := s.d.docker(ctx, &out, &errb, args...); err != nil {
		return "", fmt.Errorf("psql %q: %w: %s", sql, err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// createCaseDB makes the case's own database: a copy of the migrated template.
func (s *pgServer) createCaseDB(ctx context.Context, spec CaseSpec, seq int) (*pgCase, error) {
	name := "bme_" + reDBName.ReplaceAllString(strings.ToLower(spec.ID), "_") + "_" + strconv.Itoa(seq)
	if len(name) > 60 {
		name = name[:60]
	}
	if _, err := s.psql(ctx, "postgres", fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, name)); err != nil {
		return nil, err
	}
	if _, err := s.psql(ctx, "postgres", fmt.Sprintf(`CREATE DATABASE "%s" TEMPLATE uzi`, name)); err != nil {
		return nil, err
	}
	return &pgCase{s: s, name: name, dsn: s.dsn(name)}, nil
}

func (c *pgCase) info() *PostgresInfo {
	return &PostgresInfo{
		Image: c.s.image, Container: c.s.name, Addr: "127.0.0.1:" + strconv.Itoa(c.s.port),
		Database: c.name, Server: c.s.version,
	}
}

// drop removes the case's database, best effort and bounded: the container is removed at the end of
// the run anyway.
func (c *pgCase) drop() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, _ = c.s.psql(ctx, "postgres", fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, c.name))
}

// stop removes the container (and its anonymous volume) by its exact name.
func (s *pgServer) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = s.d.docker(ctx, nil, nil, "rm", "-f", "-v", s.name)
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}
