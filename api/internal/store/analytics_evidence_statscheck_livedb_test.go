//go:build analyticsevidence

package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4921: the database half of the planner-statistics proof. The pure half (parsing, record
// comparison, the comparator) is analytics_evidence_statscheck_test.go and runs in the untagged
// build; the mechanism, the limits and the recipe are documented in the header of
// analytics_evidence_livedb_test.go.

// ---- reference inputs ----

// prepareStatsInputs reads the export tree identity and, with UZI_EVIDENCE_STATS_REF, the reference
// log. A paired or stats-only run refuses to start without the tree file.
func (h *evHarness) prepareStatsInputs() error {
	paired := os.Getenv("UZI_EVIDENCE_STATS_REF") != "" || h.statsOnly
	cwd, err := os.Getwd()
	if err == nil {
		h.tree, err = evFindTree(cwd)
	}
	if h.tree == nil && paired {
		return fmt.Errorf("a paired or stats-only run needs the export root's .evidence-tree file: %w", err)
	}
	path := os.Getenv("UZI_EVIDENCE_STATS_REF")
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // G304/G703: the operator-chosen reference log of a measurement harness that never runs in CI
	if err != nil {
		return fmt.Errorf("read UZI_EVIDENCE_STATS_REF: %w", err)
	}
	sum := sha256.Sum256(raw)
	h.statsRefSHA256 = hex.EncodeToString(sum[:])
	h.statsRef = evParseEvidenceLog(string(raw))
	return nil
}

// validateStatsRef refuses a reference that is not exactly one complete run of the same
// configuration and tree as this one.
func (h *evHarness) validateStatsRef() error {
	if h.statsRef == nil {
		return nil
	}
	local := map[string]string{"ONLY": os.Getenv("UZI_EVIDENCE_ONLY"), "REL_INDEX": os.Getenv("UZI_EVIDENCE_REL_INDEX")}
	if fails := evValidateReference(h.statsRef, local, h.tree); len(fails) > 0 {
		return fmt.Errorf("UZI_EVIDENCE_STATS_REF refused: %s", strings.Join(fails, "; "))
	}
	return nil
}

// assertQuiescent checks, at the instant it passes, that no other backend of this database holds a
// transaction id or snapshot, and that no replication slot or prepared transaction exists. Of the
// backends of no database only walsenders are counted (a background worker such as the logical
// replication launcher can briefly hold a backend_xmin and is not a writer). It is not a proof that
// nothing else wrote: a writer that committed before a poll is invisible to it; a plain VACUUM
// shows only a snapshot (no xid), and an ANALYZE shows one until it takes an xid to write
// pg_statistic, so either can be excused by the settle below if it began after the start bound (or
// there is none) and ends within the settle. The statistics records are what catch such a change
// (a paired run fails closed on any differing field). PostgreSQL 18 shows backend_xid and
// backend_xmin of every session to every role, but nulls xact_start and backend_start for a role
// without pg_read_all_stats: the start bound below then treats such a holder of this database as
// overlapping (fail closed). It nulls backend_type too, so for such a role a walsender of no
// database falls outside evQuiescentScope (not fail closed); the fixture role is a superuser, which
// sees every column. In a paired or stats-only run
// autovacuum must be off, and this check asserts it; in an unpaired run autovacuum off is an
// operator requirement this check does not enforce.
//
// A backend holding a transaction id, a replication slot or a prepared transaction fails it at once. A
// backend that holds only a snapshot (backend_xmin without backend_xid, which a REPEATABLE READ
// request whose client deadline expired keeps until the server sees pgx's asynchronous cancel) is
// re-checked every evQuiescentPoll for up to evQuiescentSettle and fails, naming each offender, only
// if it persists.
func (h *evHarness) assertQuiescent(when string) error { return h.assertQuiescentSince(when, "") }

// assertQuiescentSince is assertQuiescent with a start bound: any backend holding an xid or a
// snapshot whose transaction started before since (a server clock_timestamp() text, "" for no
// bound) overlapped the writes the bound follows, so it fails at once and the settle never excuses
// it. A holder without a transaction start (a walsender) counts by its backend start. Only a holder
// that started after since may still settle.
func (h *evHarness) assertQuiescentSince(when, since string) error {
	sinceLit := `'-infinity'::timestamptz`
	if since != "" {
		sinceLit = evQuoteLit(since) + `::timestamptz`
	}
	if h.requireQuiet {
		var av string
		if err := h.evQuery(`SHOW autovacuum`, &av); err != nil {
			return fmt.Errorf("quiescence %s: %w", when, err)
		}
		if av != "off" {
			return fmt.Errorf("quiescence %s: autovacuum = %s, a paired or stats-only run needs the database started with autovacuum off", when, av)
		}
	}
	deadline := time.Now().Add(evQuiescentSettle)
	for {
		var xidHolders, xminHolders, slots, prepared, overlapping int64
		err := h.evQuery(`SELECT (SELECT count(*) FROM pg_stat_activity WHERE `+evQuiescentScope+` AND backend_xid IS NOT NULL),
		                        (SELECT count(*) FROM pg_stat_activity WHERE `+evQuiescentScope+` AND backend_xid IS NULL AND backend_xmin IS NOT NULL),
		                        (SELECT count(*) FROM pg_replication_slots), (SELECT count(*) FROM pg_prepared_xacts),
		                        (SELECT count(*) FROM pg_stat_activity WHERE `+evQuiescentScope+` AND (backend_xid IS NOT NULL OR backend_xmin IS NOT NULL)
		                           AND coalesce(xact_start, backend_start, '-infinity'::timestamptz) < `+sinceLit+`)`, &xidHolders, &xminHolders, &slots, &prepared, &overlapping)
		if err != nil {
			return fmt.Errorf("quiescence %s: %w", when, err)
		}
		if overlapping != 0 {
			return fmt.Errorf("the database is not quiescent %s: %d other backends hold an xid or a snapshot that started before %s, so they overlapped the writes%s",
				when, overlapping, since, h.quiescentOffenders())
		}
		if xidHolders != 0 || slots != 0 || prepared != 0 {
			return fmt.Errorf("the database is not quiescent %s: %d other backends hold an xid, %d hold only a snapshot, %d replication slots, %d prepared transactions%s",
				when, xidHolders, xminHolders, slots, prepared, h.quiescentOffenders())
		}
		if xminHolders == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("the database is not quiescent %s: %d other backends still hold a snapshot after %s%s", when, xminHolders, evQuiescentSettle, h.quiescentOffenders())
		}
		select {
		case <-h.ctx.Done():
			return fmt.Errorf("quiescence %s: %w", when, h.ctx.Err())
		case <-time.After(evQuiescentPoll):
		}
	}
}

// assertQuietIfRequired is assertQuiescent for the checks that only a paired or stats-only run needs
// (the pin start and the index build and drop): an ordinary unpaired run skips them. The two
// landable-write checks are not among them: they run in every mode through assertQuiescent. An
// autovacuum worker fails them at once if it holds an xid or, in the check after the writes, began
// before the bound; otherwise it fails only if its snapshot outlasts the settle. So an unpaired run
// still needs a database run with autovacuum off, which only a paired or stats-only run asserts.
func (h *evHarness) assertQuietIfRequired(when string) error {
	if !h.requireQuiet {
		return nil
	}
	return h.assertQuiescent(when)
}

// evQuiescentScope is the pg_stat_activity filter of assertQuiescent: the backends of this database
// and every walsender, never the harness connection itself.
const evQuiescentScope = `(datname = current_database() OR backend_type = 'walsender') AND pid <> pg_backend_pid()`

// evQuiescentSettle bounds how long assertQuiescent waits for a snapshot-only holder to go away and
// evQuiescentPoll is the pause between its re-checks. The bound is set above the 8 s
// statement_timeout (and the 8 s client deadline) of store.RunAnalyticsSnapshot.
const (
	evQuiescentSettle = 10 * time.Second
	evQuiescentPoll   = 50 * time.Millisecond
)

// quiescentOffenders renders each backend holding an xid or a snapshot (pid, type, state, xact_start
// and the first 80 characters of its query) as an error suffix; a failed read renders its error.
func (h *evHarness) quiescentOffenders() string {
	var list string
	err := h.evQuery(`SELECT coalesce(string_agg(format('pid=%s type=%s state=%s xact_start=%s xid=%s xmin=%s query=%L', pid, backend_type, coalesce(state, '-'), coalesce(xact_start::text, '-'),
	         coalesce(backend_xid::text, '-'), coalesce(backend_xmin::text, '-'), left(coalesce(query, ''), 80)), '; ' ORDER BY pid), '')
	 FROM pg_stat_activity WHERE `+evQuiescentScope+` AND (backend_xid IS NOT NULL OR backend_xmin IS NOT NULL)`, &list)
	if err != nil {
		return fmt.Sprintf(" (offenders unreadable: %v)", err)
	}
	if list == "" {
		return ""
	}
	return " (offenders: " + list + ")"
}

// ---- pin ----

// evPin is the dedicated connection the pins run ANALYZE VERBOSE on, with its notice capture.
type evPin struct {
	conn    *pgx.Conn
	notices []string
}

func (p *evPin) scan(ctx context.Context, sql string, dst ...any) error {
	return p.conn.QueryRow(ctx, sql, pgx.QueryExecModeSimpleProtocol).Scan(dst...)
}

func (h *evHarness) pinConnection() (*evPin, error) {
	if h.pin != nil {
		return h.pin, nil
	}
	cfg, err := pgx.ParseConfig(os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		return nil, fmt.Errorf("pin connection config: %w", err)
	}
	p := &evPin{}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { p.notices = append(p.notices, n.Message) }
	c, err := pgx.ConnectConfig(h.ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("pin connection: %w", err)
	}
	p.conn = c
	h.t.Cleanup(func() { _ = c.Close(context.Background()) })
	// Registered after the close, so it runs first: a failed run still gives the overrides back.
	h.t.Cleanup(func() {
		if err := h.resetOverrides(context.Background(), false); err != nil {
			h.t.Logf("STATS-OVERRIDES cleanup reset failed: %v", err)
		}
	})
	// The pin writes (ALTER TABLE, ANALYZE), so before anything else runs on it, it must reach the
	// throwaway database the harness measures: a multi-host DSN could otherwise land it on another
	// server. The marker is re-proved on the pin connection itself, and the database identity must
	// equal the harness connection's (evCheckPin). This holds for a direct connection; a pooler that
	// routes each statement to a different server is not supported.
	var marker int64
	markerErr := c.QueryRow(h.ctx, `SELECT count(*) FROM uzi_test_harness.database_marker WHERE marker = 'recovery-reset-v1'`, pgx.QueryExecModeSimpleProtocol).Scan(&marker)
	var pinID, harnessID string
	pinErr := c.QueryRow(h.ctx, evDatabaseIdentitySQL, pgx.QueryExecModeSimpleProtocol).Scan(&pinID)
	harnessErr := h.evQuery(evDatabaseIdentitySQL, &harnessID)
	if err := evCheckPin(marker, markerErr, pinID, pinErr, harnessID, harnessErr); err != nil {
		return nil, err
	}
	// lc_messages = 'C' keeps the ANALYZE VERBOSE line the pin parses in English whatever the
	// server's locale; it needs a superuser or GRANT SET ON PARAMETER lc_messages, which the
	// throwaway postgres POSTGRES_USER provides (the SET fails the pin otherwise).
	// extra_float_digits = 3 makes every float the connection renders into compared text exact.
	for _, set := range []string{`SET statement_timeout = 0`, `SET lc_messages = 'C'`, `SET extra_float_digits = 3`} {
		if _, err := c.Exec(h.ctx, set, pgx.QueryExecModeSimpleProtocol); err != nil {
			return nil, fmt.Errorf("pin connection %s: %w", set, err)
		}
	}
	h.pin = p
	return p, nil
}

// evDatabaseIdentitySQL names the server and database a connection reached, independent of the
// session's TimeZone and DateStyle: the cluster's system identifier (unique per initdb, shared only
// by a standby or a copied data directory) and its postmaster start time (almost surely distinct
// between two servers) name the server, the oid and name the database.
const evDatabaseIdentitySQL = `SELECT (SELECT system_identifier FROM pg_control_system())::text || '/' || extract(epoch FROM pg_postmaster_start_time())::text || '/' || (SELECT oid FROM pg_database WHERE datname = current_database())::text || '/' || current_database()`

func (h *evHarness) coveredTables() []string {
	if h.covered != nil {
		return h.covered
	}
	return evCoveredTables
}

// designatedTarget reads attstattarget of the designated column: set is false for the default.
func (h *evHarness) designatedTarget(p *evPin, table, col string) (target int, set bool, err error) {
	var v *int16
	err = p.scan(h.ctx, `SELECT a.attstattarget FROM pg_attribute a WHERE a.attrelid = to_regclass(`+evQuoteLit(table)+`) AND a.attname = `+evQuoteLit(col)+` AND NOT a.attisdropped`, &v)
	if err != nil {
		return 0, false, fmt.Errorf("attstattarget of %s.%s: %w", table, col, err)
	}
	if v == nil || *v < 0 {
		return 0, false, nil
	}
	return int(*v), true, nil
}

// pinTable raises the designated column's target when the table needs it, runs ANALYZE VERBOSE and
// proves it read every block and kept every live row.
func (h *evHarness) pinTable(p *evPin, table string) error {
	q, lit := pgx.Identifier{table}.Sanitize(), evQuoteLit(table)
	var rows, blocks int64
	if err := p.scan(h.ctx, "SELECT count(*) FROM "+q, &rows); err != nil {
		return err
	}
	if err := p.scan(h.ctx, `SELECT pg_relation_size(to_regclass(`+lit+`)) / current_setting('block_size')::bigint`, &blocks); err != nil {
		return err
	}
	need := max(rows, blocks)
	target, raise, err := evNeededTarget(need)
	if err != nil {
		return err
	}
	col := evDesignatedColumn[table]
	if raise {
		if col == "" {
			return fmt.Errorf("%s needs a full-sample ANALYZE (%d rows or blocks) but has no designated column", table, need)
		}
		cur, set, err := h.designatedTarget(p, table, col)
		if err != nil {
			return err
		}
		if !set || cur < target {
			if _, err := p.conn.Exec(h.ctx, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET STATISTICS %d", q, pgx.Identifier{col}.Sanitize(), target), pgx.QueryExecModeSimpleProtocol); err != nil {
				return fmt.Errorf("raise the statistics target of %s.%s: %w", table, col, err)
			}
		}
	}
	eff := evStatsDefaultTarget
	if col != "" {
		cur, set, err := h.designatedTarget(p, table, col)
		if err != nil {
			return err
		}
		eff = evEffectiveTarget(cur, set)
	}
	if int64(eff)*evStatsRowsPerTarget < need {
		return fmt.Errorf("%s: effective statistics target %d samples %d rows, the table needs %d", table, eff, int64(eff)*evStatsRowsPerTarget, need)
	}
	p.notices = nil
	if _, err := p.conn.Exec(h.ctx, "ANALYZE VERBOSE "+q, pgx.QueryExecModeSimpleProtocol); err != nil {
		return fmt.Errorf("ANALYZE %s: %w", table, err)
	}
	info, err := evParseAnalyzeNotice(table, p.notices)
	if err != nil {
		return err
	}
	if err := evVerifyAnalyze(info, blocks, rows); err != nil {
		return err
	}
	var reltuples float64
	if err := p.scan(h.ctx, `SELECT reltuples::float8 FROM pg_class WHERE oid = to_regclass(`+lit+`)`, &reltuples); err != nil {
		return err
	}
	if int64(reltuples) != rows {
		return fmt.Errorf("%s: pg_class.reltuples = %.0f after the pin, count(*) = %d", table, reltuples, rows)
	}
	var statsColumns, columns int64
	if err := p.scan(h.ctx, `SELECT (SELECT count(DISTINCT s.attname) FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = `+lit+`),
	 (SELECT count(*) FROM pg_attribute a WHERE a.attrelid = to_regclass(`+lit+`) AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated <> 'v')`, &statsColumns, &columns); err != nil {
		return err
	}
	if err := evCheckStatsRows(table, statsColumns, columns, rows); err != nil {
		return err
	}
	h.logf("PIN %s rows=%d blocks=%d target=%d scanned=%d/%d sample=%d", table, rows, blocks, eff, info.scanned, info.pages, info.sample)
	return nil
}

// pinStats is evPinStats: analyze every covered table to a full sample and prove it.
func (h *evHarness) pinStats(phase string) error {
	// Nothing but this process may have written since the previous check: a writer between the
	// landable step and this pin would change the rows the full-sample ANALYZE reads. Only a paired
	// or stats-only run is quiet by contract; an unpaired run may have autovacuum on.
	if err := h.assertQuietIfRequired("at the start of the " + phase + " pin"); err != nil {
		return err
	}
	p, err := h.pinConnection()
	if err != nil {
		return err
	}
	var dst string
	if err := p.scan(h.ctx, `SELECT current_setting('default_statistics_target')`, &dst); err != nil {
		return err
	}
	if dst != "100" {
		return fmt.Errorf("default_statistics_target = %s, want 100", dst)
	}
	tables := h.coveredTables()
	if h.requireQuiet {
		var touched string
		if err := p.scan(h.ctx, `SELECT coalesce(string_agg(relname::text, ',' ORDER BY relname), '') FROM pg_stat_user_tables
		 WHERE schemaname = current_schema() AND relname = ANY(`+evSQLTextArray(tables)+`) AND (last_autovacuum IS NOT NULL OR last_autoanalyze IS NOT NULL)`, &touched); err != nil {
			return err
		}
		if touched != "" {
			return fmt.Errorf("autovacuum or autoanalyze touched %s: run the database with autovacuum off", touched)
		}
	}
	h.logf("PIN phase=%s", phase)
	for _, t := range tables {
		if err := h.pinTable(p, t); err != nil {
			return fmt.Errorf("pin %s: %w", t, err)
		}
	}
	return h.checkNoStrayTargets(p, tables)
}

// checkNoStrayTargets fails when any column of a covered table or of one of its indexes other than
// the designated one carries a non-default statistics target.
func (h *evHarness) checkNoStrayTargets(p *evPin, tables []string) error {
	arr := evSQLTextArray(tables)
	rows, err := p.conn.Query(h.ctx, `SELECT c.relname::text, a.attname::text FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
	 WHERE a.attnum > 0 AND NOT a.attisdropped AND a.attstattarget IS NOT NULL AND a.attstattarget <> -1
	   AND c.relnamespace = to_regnamespace(current_schema())
	   AND (c.relname = ANY(`+arr+`) OR c.oid IN (SELECT i.indexrelid FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid
	        WHERE t.relnamespace = to_regnamespace(current_schema()) AND t.relname = ANY(`+arr+`)))
	 ORDER BY 1, 2`, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return err
	}
	type rel struct{ table, col string }
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
		var x rel
		return x, r.Scan(&x.table, &x.col)
	})
	if err != nil {
		return err
	}
	var stray []string
	for _, f := range found {
		if evDesignatedColumn[f.table] != f.col {
			stray = append(stray, f.table+"."+f.col)
		}
	}
	if len(stray) > 0 {
		return fmt.Errorf("columns with a non-default statistics target besides the designated ones: %v", stray)
	}
	return nil
}

// resetOverrides gives the designated columns' statistics targets back (SET STATISTICS DEFAULT).
// It returns every failure; "STATS-OVERRIDES reset" is logged only when all of them succeeded.
func (h *evHarness) resetOverrides(ctx context.Context, log bool) error {
	if h.pin == nil {
		return nil
	}
	var errs []error
	for _, t := range evCoveredTables {
		col := evDesignatedColumn[t]
		if col == "" {
			continue
		}
		var err error
		if h.resetFault != nil {
			err = h.resetFault(t)
		}
		if err == nil {
			_, err = h.pin.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET STATISTICS DEFAULT", pgx.Identifier{t}.Sanitize(), pgx.Identifier{col}.Sanitize()), pgx.QueryExecModeSimpleProtocol)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("reset of %s.%s: %w", t, col, err))
			if log {
				h.logf("STATS-OVERRIDES reset of %s.%s failed: %v", t, col, err)
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if log {
		h.logf("STATS-OVERRIDES reset")
	}
	return nil
}

// ---- records ----

// evTableRecordSQL builds one table record as a jsonb object of text values. @TBL@ is the quoted
// table, @LIT@ the table name as a literal and @PK@ the row-identity expression over the alias x.
const evTableRecordSQL = `SELECT jsonb_build_object(
 'reltuples', c.reltuples::text,
 'relpages', c.relpages::text,
 'relallvisible', c.relallvisible::text,
 'reloptions', coalesce(c.reloptions::text, 'none'),
 'blocks', (pg_relation_size(c.oid) / current_setting('block_size')::bigint)::text,
 'rows', (SELECT count(*) FROM @TBL@)::text,
 'target_overrides', coalesce((SELECT string_agg(a.attname::text || '=' || a.attstattarget::text, ',' ORDER BY a.attnum) FROM pg_attribute a
     WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attstattarget IS NOT NULL AND a.attstattarget <> -1), ''),
 'pg_stats_rows', (SELECT count(*) FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = @LIT@)::text,
 'pg_stats_legacy_md5', (SELECT coalesce(md5(string_agg(format('%s|%s|%s|%s|%s|%s|%s|%s', attname, inherited, null_frac, n_distinct, correlation, most_common_vals::text, most_common_freqs::text, histogram_bounds::text), E'\n' ORDER BY attname, inherited)), 'none')
     FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = @LIT@),
 'pg_stats_full_md5', (SELECT coalesce(md5(string_agg(s::text, E'\n' ORDER BY s.attname, s.inherited)), 'none')
     FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = @LIT@),
 'pg_stats_ext_rows', (SELECT count(*) FROM pg_stats_ext e WHERE e.schemaname = current_schema() AND e.tablename = @LIT@)::text,
 'pg_stats_ext_md5', (SELECT coalesce(md5(string_agg(e::text, E'\n' ORDER BY e.statistics_schemaname, e.statistics_name, e.inherited)), 'none')
     FROM pg_stats_ext e WHERE e.schemaname = current_schema() AND e.tablename = @LIT@),
 'pg_stats_ext_exprs_rows', (SELECT count(*) FROM pg_stats_ext_exprs x WHERE x.schemaname = current_schema() AND x.tablename = @LIT@)::text,
 'pg_stats_ext_exprs_md5', (SELECT coalesce(md5(string_agg(x::text, E'\n' ORDER BY x.statistics_schemaname, x.statistics_name, x.expr, x.inherited)), 'none')
     FROM pg_stats_ext_exprs x WHERE x.schemaname = current_schema() AND x.tablename = @LIT@),
 'layout_md5', (SELECT coalesce(md5(string_agg(x.ctid::text || ':' || @PK@, ',' ORDER BY x.ctid)), 'none') FROM @TBL@ x),
 'constraints_md5', (SELECT coalesce(md5(string_agg(conname::text || ':' || pg_get_constraintdef(oid), E'\n' ORDER BY conname)), 'none') FROM pg_constraint WHERE conrelid = c.oid)
)::text FROM pg_class c WHERE c.oid = to_regclass(@LIT@)`

// evIndexRecordSQL builds one index record; @LIT@ is the index name as a literal.
const evIndexRecordSQL = `SELECT jsonb_build_object(
 'reltuples', c.reltuples::text,
 'relpages', c.relpages::text,
 'blocks', (pg_relation_size(c.oid) / current_setting('block_size')::bigint)::text,
 'size_bytes', pg_relation_size(c.oid)::text,
 'reloptions', coalesce(c.reloptions::text, 'none'),
 'oid_rank', (SELECT count(*) FROM pg_index i2 WHERE i2.indrelid = i.indrelid AND i2.indexrelid <= i.indexrelid)::text,
 'def_md5', md5(pg_get_indexdef(c.oid) || ' valid=' || i.indisvalid::text || ' ready=' || i.indisready::text || ' checkxmin=' || i.indcheckxmin::text),
 'target_overrides', coalesce((SELECT string_agg(a.attname::text || '=' || a.attstattarget::text, ',' ORDER BY a.attnum) FROM pg_attribute a
     WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attstattarget IS NOT NULL AND a.attstattarget <> -1), ''),
 'expr_stats_md5', (SELECT coalesce(md5(string_agg(s::text, E'\n' ORDER BY s.attname, s.inherited)), 'none')
     FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = c.relname::text)
)::text FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid WHERE c.oid = to_regclass(@LIT@)`

// evSchemaRecordSQL digests the views and functions of the dependency closure (the expanded views
// and the application functions the statements and those views call: definition, volatility, cost),
// by name in a deterministic order, so an unrelated migration function cannot fail a phase. The
// closure is the same in every phase (schemaClosure). @VIEWS@ and @FUNCS@ are the closure's oid[]
// expressions (evOIDArray).
const evSchemaRecordSQL = `SELECT jsonb_build_object(
 'views_rows', (SELECT count(*) FROM pg_class c WHERE c.oid = ANY(@VIEWS@))::text,
 'views_md5', (SELECT coalesce(md5(string_agg(c.relname::text || ':' || c.relkind::text || ':' || pg_get_viewdef(c.oid, true), E'\n' ORDER BY c.relname)), 'none')
     FROM pg_class c WHERE c.oid = ANY(@VIEWS@)),
 'functions_rows', (SELECT count(*) FROM pg_proc p WHERE p.oid = ANY(@FUNCS@))::text,
 'functions_md5', (SELECT coalesce(md5(string_agg(p.proname::text || '(' || pg_get_function_identity_arguments(p.oid) || '):' || p.provolatile::text || ':' || p.procost::text || ':' || p.proparallel::text || ':' || pg_get_functiondef(p.oid),
     E'\n' ORDER BY p.proname, pg_get_function_identity_arguments(p.oid))), 'none')
     FROM pg_proc p WHERE p.oid = ANY(@FUNCS@))
)::text`

// evDatabaseRecordSQL reads the collation and locale identity of the database; columns a server
// version lacks read as empty through to_jsonb.
const evDatabaseRecordSQL = `SELECT jsonb_build_object(
 'datcollate', d.datcollate::text,
 'datctype', d.datctype::text,
 'encoding', pg_encoding_to_char(d.encoding),
 'datlocprovider', coalesce(to_jsonb(d) ->> 'datlocprovider', ''),
 'datcollversion', coalesce(to_jsonb(d) ->> 'datcollversion', ''),
 'datlocale', coalesce(to_jsonb(d) ->> 'datlocale', ''),
 'daticulocale', coalesce(to_jsonb(d) ->> 'daticulocale', ''),
 'daticurules', coalesce(to_jsonb(d) ->> 'daticurules', '')
)::text FROM pg_database d WHERE d.datname = current_database()`

// evSettingsSQL reads the planner-relevant settings as one jsonb object.
const evSettingsSQL = `SELECT coalesce(jsonb_object_agg(name, setting)::text, '{}') FROM pg_settings
 WHERE category LIKE 'Query Tuning%' OR name LIKE 'jit%' OR name LIKE 'max\_parallel%'
    OR name IN ('work_mem', 'hash_mem_multiplier', 'max_worker_processes', 'default_statistics_target', 'server_version_num', 'block_size',
                'extra_float_digits', 'TimeZone', 'DateStyle', 'IntervalStyle', 'lc_messages', 'parallel_leader_participation')`

func (h *evHarness) recordJSON(sql string) (map[string]string, error) {
	var js string
	if err := h.evQuery(sql, &js); err != nil {
		return nil, err
	}
	m := map[string]string{}
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		return nil, fmt.Errorf("decode %.60q: %w", js, err)
	}
	return m, nil
}

// pkExpr is the row identity of a table in the layout digest: its primary key columns, or the whole
// row when it has none. The expression reads the alias x.
func (h *evHarness) pkExpr(table string) (string, error) {
	cols, err := h.evStrings(`SELECT a.attname::text FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
	 WHERE i.indrelid = to_regclass(` + evQuoteLit(table) + `) AND i.indisprimary ORDER BY a.attnum`)
	if err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "x::text", nil
	}
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = "x." + pgx.Identifier{c}.Sanitize() + "::text"
	}
	return "concat_ws('|', " + strings.Join(parts, ", ") + ")", nil
}

func (h *evHarness) tableRecord(table string) (map[string]string, error) {
	pk, err := h.pkExpr(table)
	if err != nil {
		return nil, err
	}
	return h.recordJSON(strings.NewReplacer("@TBL@", pgx.Identifier{table}.Sanitize(), "@LIT@", evQuoteLit(table), "@PK@", pk).Replace(evTableRecordSQL))
}

func (h *evHarness) snapshotSettings() (map[string]string, error) {
	var js string
	err := store.RunAnalyticsSnapshot(h.ctx, h.pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		// Kept for parity with the harness connection, which records extra_float_digits = 3: this
		// SET changes only the compared extra_float_digits key itself. pg_settings renders
		// real-valued settings with %g whatever extra_float_digits is, so no other setting's text
		// changes.
		if _, err := s.DB().Exec(ctx, `SET LOCAL extra_float_digits = 3`); err != nil {
			return err
		}
		return s.DB().QueryRow(ctx, evSettingsSQL).Scan(&js)
	})
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		return nil, fmt.Errorf("decode settings: %w", err)
	}
	return m, nil
}

// collectStats reads every record of a phase, with the schema record of the one fixed closure
// every phase digests (schemaClosure).
func (h *evHarness) collectStats(phase string) []evStatsRecord {
	return h.collectStatsWith(phase, h.schemaClosure())
}

// evSupBaseSQLs are the statements of the sup-base body that are known before it is built: the
// supporting-failures statements and the request-only statements around them. The sup-base
// workloads are built (and read from the database) only after the rel-base body, so the union
// takes these texts as constants; enterPhase fails a phase whose closure leaves the union.
func evSupBaseSQLs() []string {
	return []string{
		store.AnalyticsOwnerSupportingFailuresSQL, store.AnalyticsAllSupportingFailuresSQL,
		store.AnalyticsTimezoneNamesSQL, store.AnalyticsUserExistsSQL,
		store.AnalyticsRepoExistsSQL, store.AnalyticsOwnerRepoAccessibleSQL,
	}
}

// schemaClosure is the closure the schema record digests in EVERY phase: the union of the
// dependency closures of every phase's statements, computed once (by the first phase entry, before
// its pin) and reused. A record built from each phase's own closure would differ between phases
// (rel-base reaches run_outcome_classes, run_usage_model_totals and fn_outcome_kind, sup-base none,
// rel-final no statement) and so could not be compared across them. Each phase still keeps its own
// closure for the completeness failures.
func (h *evHarness) schemaClosure() evClosure {
	if h.schemaClo == nil {
		perPhase := map[string][]string{}
		for p := range h.phaseStmts {
			perPhase[p] = h.phaseSQLs(p)
		}
		clo := h.expandDependencies(evUnionSQLs(perPhase, evSupBaseSQLs()))
		h.schemaClo = &clo
	}
	return *h.schemaClo
}

// collectStatsWith reads every record of a phase. A record that cannot be read is recorded with
// its error rather than dropped, so it fails the phase check instead of vanishing. The harness
// connection renders floats with extra_float_digits = 3 while it reads them.
func (h *evHarness) collectStatsWith(phase string, clo evClosure) []evStatsRecord {
	var out []evStatsRecord
	_, setErr := h.conn.Exec(h.ctx, `SET extra_float_digits = 3`, pgx.QueryExecModeSimpleProtocol)
	defer func() { _, _ = h.conn.Exec(h.ctx, `RESET extra_float_digits`, pgx.QueryExecModeSimpleProtocol) }()
	add := func(kind, name string, fields map[string]string, err error) {
		r := evStatsRecord{Phase: phase, Kind: kind, Name: name}
		if err == nil && setErr != nil {
			err = fmt.Errorf("SET extra_float_digits: %w", setErr)
		}
		if err == nil && h.collectFault != nil {
			err = h.collectFault(kind, name)
		}
		if err != nil {
			r.Err = err.Error()
		} else {
			r.Fields = fields
		}
		out = append(out, r)
	}
	tables := h.coveredTables()
	for _, t := range tables {
		f, err := h.tableRecord(t)
		add(evKindTable, t, f, err)
	}
	idx, err := h.evStrings(`SELECT indexname::text FROM pg_indexes WHERE schemaname = current_schema() AND tablename = ANY(` + evSQLTextArray(tables) + `) ORDER BY indexname`)
	if err != nil {
		add(evKindIndex, "<index list>", nil, err)
	}
	for _, ix := range idx {
		f, err := h.recordJSON(strings.ReplaceAll(evIndexRecordSQL, "@LIT@", evQuoteLit(ix)))
		add(evKindIndex, ix, f, err)
	}
	f, err := h.recordJSON(strings.NewReplacer("@VIEWS@", evOIDArray(clo.views), "@FUNCS@", evOIDArray(clo.funcs)).Replace(evSchemaRecordSQL))
	add(evKindSchema, evKindSchema, f, err)
	f, err = h.recordJSON(evDatabaseRecordSQL)
	add(evKindDatabase, evKindDatabase, f, err)
	f, err = h.recordJSON(evSettingsSQL)
	add(evKindSetConn, evKindSetConn, f, err)
	f, err = h.snapshotSettings()
	add(evKindSetSnap, evKindSetSnap, f, err)
	return out
}

// logStatsDiag logs the diagnostics-only lines of a phase (never compared, never gating): an md5 of
// all settings and the btree height of every btree index.
func (h *evHarness) logStatsDiag(phase string, recs []evStatsRecord) {
	var sum string
	if err := h.evQuery(`SELECT coalesce(md5(string_agg(name || '=' || coalesce(setting, ''), ';' ORDER BY name)), 'none') FROM pg_settings`, &sum); err != nil {
		h.logf("STATS-DIAG phase=%s all_settings_md5=unavailable err=%v", phase, err)
	} else {
		h.logf("STATS-DIAG phase=%s all_settings_md5=%s", phase, sum)
	}
	var indexes []string
	for _, r := range recs {
		if r.Kind == evKindIndex && r.Err == "" {
			indexes = append(indexes, r.Name)
		}
	}
	_, err := h.conn.Exec(h.ctx, `CREATE EXTENSION IF NOT EXISTS pageinspect WITH SCHEMA uzi_test_harness`, pgx.QueryExecModeSimpleProtocol)
	for _, ix := range indexes {
		if err != nil {
			h.logf("BTREE-DIAG phase=%s index=%s level=unavailable fastlevel=unavailable", phase, ix)
			continue
		}
		var level, fast int64
		if qerr := h.evQuery(`SELECT level, fastlevel FROM uzi_test_harness.bt_metap(`+evQuoteLit(pgx.Identifier{ix}.Sanitize())+`)`, &level, &fast); qerr != nil {
			h.logf("BTREE-DIAG phase=%s index=%s level=unavailable fastlevel=unavailable", phase, ix)
			continue
		}
		h.logf("BTREE-DIAG phase=%s index=%s level=%d fastlevel=%d", phase, ix, level, fast)
	}
}

// ---- dependency and record completeness ----

// pgIndexNames lists the indexes of the covered tables from pg_index, a query independent of the
// one collectStats uses.
func (h *evHarness) pgIndexNames(tables []string) ([]string, error) {
	return h.evStrings(`SELECT ic.relname::text FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_class t ON t.oid = i.indrelid
	 WHERE t.relnamespace = to_regnamespace(current_schema()) AND t.relname = ANY(` + evSQLTextArray(tables) + `) ORDER BY 1`)
}

// evClosure is the catalog closure of a phase's statements: the views (oids) and the application
// functions (oids) they reach, and the failures of the expansion. The schema record digests
// exactly these views and functions.
type evClosure struct {
	views, funcs []int64
	fails        []string
}

// phaseSQLs lists the distinct statements the phase body will run.
func (h *evHarness) phaseSQLs(phase string) []string {
	seen := map[string]bool{}
	var sqls []string
	for _, st := range h.phaseStmts[phase] {
		if !seen[st.sql] {
			seen[st.sql] = true
			sqls = append(sqls, st.sql)
		}
	}
	return sqls
}

// evQualifiedRelSQL renders a catalog relation (alias c, its namespace n) in the scanner's name form:
// bare in the current schema, schema.name elsewhere.
const evQualifiedRelSQL = `CASE WHEN n.nspname = current_schema() THEN c.relname::text ELSE n.nspname::text || '.' || c.relname::text END`

// resolveCall resolves a call name of a statement or function body to the application functions
// (oids) it can mean. A built-in or SQL syntax resolves to none. It fails closed: a call that is
// neither an application function of the current schema, a built-in nor SQL syntax is an error, and
// so is a call that names another schema than the current one or pg_catalog.
func (h *evHarness) resolveCall(cur, call string) ([]int64, error) {
	schema, ident := evSplitCall(call)
	switch schema {
	case "", cur:
	case "pg_catalog", "information_schema":
		return nil, nil
	default:
		return nil, fmt.Errorf("function call %s names schema %s, outside the current schema %s and pg_catalog", call, schema, cur)
	}
	oids, err := h.evStrings(`SELECT p.oid::text FROM pg_proc p WHERE p.proname = ` + evQuoteLit(ident) + ` AND p.pronamespace = to_regnamespace(current_schema()) ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("function lookup %s: %w", call, err)
	}
	if len(oids) > 0 {
		out := make([]int64, 0, len(oids))
		for _, o := range oids {
			n, err := strconv.ParseInt(o, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("function lookup %s: %w", call, err)
			}
			out = append(out, n)
		}
		return out, nil
	}
	if schema == "" {
		if evIsSyntaxCall(ident) {
			return nil, nil
		}
		var builtin bool
		if err := h.evQuery(`SELECT EXISTS (SELECT 1 FROM pg_proc WHERE proname = `+evQuoteLit(ident)+` AND pronamespace = 'pg_catalog'::regnamespace) OR to_regtype(`+evQuoteLit(ident)+`) IS NOT NULL`, &builtin); err != nil {
			return nil, fmt.Errorf("function lookup %s: %w", call, err)
		}
		if builtin {
			return nil, nil
		}
	}
	return nil, fmt.Errorf("function call %s does not resolve to an application function, a built-in or SQL syntax", call)
}

// expandDependencies holds every relation the statements read to the covered list and returns the
// closure it walked. Views are expanded recursively through pg_depend and pg_rewrite, with the
// functions they call. Every application function reached (a name in the statements or a view or
// function body that resolves in the current schema) is followed: a LANGUAGE sql function with an
// old-style body is parsed, any other function is followed through pg_depend (which records the
// relations and functions of a new-style SQL body) and a function whose body cannot be analysed
// that way (another language) is an error naming it. A relation outside the current schema that is
// not in pg_catalog, a materialized view that is not covered, an unresolved application call and a
// schema-qualified call to another schema are errors too.
func (h *evHarness) expandDependencies(sqls []string) evClosure {
	var clo evClosure
	fail := func(format string, a ...any) { clo.fails = append(clo.fails, fmt.Sprintf(format, a...)) }
	covered := h.coveredTables()
	var cur string
	if err := h.evQuery(`SELECT current_schema()`, &cur); err != nil {
		fail("current_schema: %v", err)
		return clo
	}
	var rels []string
	var funcs []int64
	seenRel, seenFn, seenCall := map[string]bool{}, map[int64]bool{}, map[string]bool{}
	viewSet, funcSet := map[int64]bool{}, map[int64]bool{}
	enqueue := func(sql string) {
		rels = append(rels, evSQLDeps(sql)...)
		for _, call := range evSQLCalls(sql) {
			if seenCall[call] {
				continue
			}
			seenCall[call] = true
			oids, err := h.resolveCall(cur, call)
			if err != nil {
				fail("%v", err)
				continue
			}
			funcs = append(funcs, oids...)
		}
	}
	// refs queues what a catalog object references: relations and functions, any schema.
	refs := func(what, depSQL string) {
		names, err := h.evStrings(depSQL)
		if err != nil {
			fail("%s dependencies: %v", what, err)
			return
		}
		for _, n := range names {
			switch kind, rest, _ := strings.Cut(n, "|"); kind {
			case "rel":
				rels = append(rels, rest)
			case "fn":
				nsp, oid, _ := strings.Cut(rest, "|")
				id, err := strconv.ParseInt(oid, 10, 64)
				switch {
				case err != nil:
					fail("%s dependencies: bad function oid %q", what, oid)
				case nsp == "pg_catalog":
				case nsp != cur:
					fail("%s calls a function in schema %s, outside the current schema %s and pg_catalog", what, nsp, cur)
				default:
					funcs = append(funcs, id)
				}
			}
		}
	}
	for _, s := range sqls {
		enqueue(s)
	}
	for len(rels) > 0 || len(funcs) > 0 {
		if len(funcs) > 0 {
			oid := funcs[len(funcs)-1]
			funcs = funcs[:len(funcs)-1]
			if seenFn[oid] {
				continue
			}
			seenFn[oid] = true
			var sig, src, lang, kind string
			var newBody, extension bool
			if err := h.evQuery(fmt.Sprintf(`SELECT p.proname::text || '(' || pg_get_function_identity_arguments(p.oid) || ')', p.prosrc, l.lanname::text, p.prokind::text, p.prosqlbody IS NOT NULL,
			 EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
			 FROM pg_proc p JOIN pg_language l ON l.oid = p.prolang WHERE p.oid = %d`, oid), &sig, &src, &lang, &kind, &newBody, &extension); err != nil {
				fail("function %d: %v", oid, err)
				continue
			}
			if extension {
				continue // an extension's function is not an application object
			}
			if kind != "f" {
				fail("function %s is of kind %q, which the dependency expansion cannot follow", sig, kind)
				continue
			}
			funcSet[oid] = true
			if lang == "sql" && !newBody {
				enqueue(src)
				continue
			}
			refs("function "+sig, fmt.Sprintf(`SELECT DISTINCT 'rel|' || `+evQualifiedRelSQL+` FROM pg_depend d JOIN pg_class c ON c.oid = d.refobjid JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE d.classid = 'pg_proc'::regclass AND d.objid = %d AND d.refclassid = 'pg_class'::regclass
			 UNION SELECT 'fn|' || n.nspname::text || '|' || p.oid::text FROM pg_depend d JOIN pg_proc p ON p.oid = d.refobjid JOIN pg_namespace n ON n.oid = p.pronamespace
			 WHERE d.classid = 'pg_proc'::regclass AND d.objid = %d AND d.refclassid = 'pg_proc'::regclass AND d.refobjid <> %d ORDER BY 1`, oid, oid, oid))
			if lang != "sql" {
				fail("function %s is LANGUAGE %s: its body cannot be analysed, only LANGUAGE sql functions are followed", sig, lang)
			}
			continue
		}
		name := rels[len(rels)-1]
		rels = rels[:len(rels)-1]
		if seenRel[name] || slices.Contains(evCatalogRelations, name) {
			continue
		}
		seenRel[name] = true
		var kind, nsp string
		var oid int64
		err := h.evQuery(`SELECT c.relkind::text, c.oid::bigint, n.nspname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.oid = to_regclass(`+evQuoteLit(pgx.Identifier(strings.Split(name, ".")).Sanitize())+`)`, &kind, &oid, &nsp)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			fail("relation %s does not exist", name)
			continue
		case err != nil:
			fail("relation %s: %v", name, err)
			continue
		}
		switch {
		case nsp == "pg_catalog":
			continue
		case nsp != cur:
			fail("relation %s is in schema %s, outside the current schema %s and pg_catalog", name, nsp, cur)
			continue
		}
		switch kind {
		case "r", "p", "m":
			// A materialized view is a stored relation with its own statistics: a base relation here.
			if !slices.Contains(covered, name) {
				fail("table %s is read by the phase's statements but is not on the covered list", name)
			}
		case "v":
			viewSet[oid] = true
			refs("view "+name, fmt.Sprintf(`SELECT DISTINCT 'rel|' || `+evQualifiedRelSQL+` FROM pg_rewrite r
			 JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
			 JOIN pg_class c ON c.oid = d.refobjid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE r.ev_class = %d AND d.refobjid <> r.ev_class
			 UNION SELECT 'fn|' || n.nspname::text || '|' || p.oid::text FROM pg_rewrite r
			 JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_proc'::regclass
			 JOIN pg_proc p ON p.oid = d.refobjid JOIN pg_namespace n ON n.oid = p.pronamespace WHERE r.ev_class = %d ORDER BY 1`, oid, oid))
		default:
			fail("relation %s has the unexpected kind %q", name, kind)
		}
	}
	clo.views, clo.funcs = slices.Sorted(maps.Keys(viewSet)), slices.Sorted(maps.Keys(funcSet))
	return clo
}

// phaseCompleteness is step 4 of the phase entry: the statements' dependencies and the records are
// complete. It returns the STATS-COMPLETE content and the failures.
func (h *evHarness) phaseCompleteness(phase string, recs []evStatsRecord, clo evClosure) (evStatsComplete, []string) {
	tables := h.coveredTables()
	idx, err := h.pgIndexNames(tables)
	var fails []string
	if err != nil {
		fails = append(fails, "index list: "+err.Error())
	}
	c := evStatsComplete{Phase: phase, Tables: slices.Clone(tables), Indexes: idx}
	fails = append(fails, clo.fails...)
	fails = append(fails, evStaticCompleteness(recs, c)...)
	return c, fails
}

// compareToReference is step 5: equality of the records with the reference's. paired is false when
// no reference was given.
func (h *evHarness) compareToReference(phase string, recs []evStatsRecord) (fails []string, paired bool) {
	switch {
	case h.refFor != nil:
		ref := h.refFor(phase, recs)
		if len(ref) == 0 {
			return []string{"the reference has no records for phase " + phase}, true
		}
		return evCompareStatsRecords(ref, recs), true
	case h.statsRef != nil:
		ref, comps := h.statsRef.records[phase], h.statsRef.complete[phase]
		if len(ref) == 0 || len(comps) != 1 {
			return []string{fmt.Sprintf("the reference has %d records and %d STATS-COMPLETE lines for phase %s", len(ref), len(comps), phase)}, true
		}
		for _, f := range evStaticCompleteness(ref, comps[0]) {
			fails = append(fails, "reference: "+f)
		}
		return append(fails, evCompareStatsRecords(ref, recs)...), true
	}
	return nil, false
}

// ---- plan-only probe ----

// probeExplain runs a plain EXPLAIN (no ANALYZE) of the statement under PREPARE in the given
// plan-cache mode and returns the JSON plan.
func (h *evHarness) probeExplain(mode string, st evStmt) ([]byte, error) {
	exec := func(sql string) error {
		_, err := h.conn.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol)
		return err
	}
	defer func() {
		_ = h.deallocateAll()
		_ = exec("RESET plan_cache_mode")
	}()
	if err := exec(fmt.Sprintf("SET plan_cache_mode = force_%s_plan", mode)); err != nil {
		return nil, err
	}
	if err := h.deallocateAll(); err != nil {
		return nil, err
	}
	if err := exec("PREPARE evprobe AS " + st.sql); err != nil {
		return nil, err
	}
	q := "EXECUTE evprobe"
	if st.args != "" {
		q += "(" + st.args + ")"
	}
	var raw []byte
	if err := h.evQuery("EXPLAIN (FORMAT JSON) "+q, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// planProbe plans every statement of the phase body in both plan-cache modes and requires every
// relation and index the plan names to have a record. No statement is executed.
func (h *evHarness) planProbe(phase string, recs []evStatsRecord) error {
	have := map[string]bool{}
	for _, r := range recs {
		have[r.Kind+"/"+r.Name] = true
	}
	done := map[string]bool{}
	n := 0
	for _, st := range h.phaseStmts[phase] {
		key := st.name + "\n" + st.sql + "\n" + st.args
		if done[key] {
			continue
		}
		done[key] = true
		for _, mode := range []string{"custom", "generic"} {
			h.attempt()
			raw, err := h.probeExplain(mode, st)
			if err != nil {
				return fmt.Errorf("probe %s (%s): %w", st.name, mode, err)
			}
			rels, idxs, err := evPlanRelations(raw)
			if err != nil {
				return fmt.Errorf("probe %s (%s): %w", st.name, mode, err)
			}
			for _, r := range rels {
				if !have[evKindTable+"/"+r] {
					return fmt.Errorf("probe %s (%s) plans relation %s, which has no record", st.name, mode, r)
				}
			}
			for _, ix := range idxs {
				if !have[evKindIndex+"/"+ix] {
					return fmt.Errorf("probe %s (%s) plans index %s, which has no record", st.name, mode, ix)
				}
			}
			n++
		}
	}
	h.logf("PLAN-PROBE phase=%s plans=%d", phase, n)
	return nil
}

// ---- phase entry ----

// statsFail logs the STATS-CHECK FAIL line of a phase and returns it as the error.
func (h *evHarness) statsFail(phase, reason string) error {
	h.logf("STATS-CHECK FAIL phase=%s reasons=%s", phase, reason)
	return fmt.Errorf("STATS-CHECK FAIL phase=%s: %s", phase, reason)
}

// beginPhase announces a phase before its body runs. The call site makes it before the phase's
// body; of the writes, the rel-idx index build and the rel-final index drop come after it, while
// the landable writes and the DROP INDEX IF EXISTS of rel-base run before the rel-base
// announcement (no EXPLAIN, timing or request is among them). enterPhase passes the gate the
// announcement opened: an EXPLAIN, timing or request started between the two is a violation
// (evGate), so moving enterPhase after the body fails the run.
func (h *evHarness) beginPhase(phase string) { h.gate.begin(phase) }

// enterPhase is the gate every Reliability phase passes before any EXPLAIN, timing or request of
// its body runs. Steps in order (the numbering of the header of analytics_evidence_livedb_test.go):
// 1 pin (sup-base re-records without a pin); 2 the afterPin hook; 3 collect and log the records;
// 4 dependency and record completeness; 5 equality with the reference (sup-base also with this
// run's own rel-base records), after which the gate is passed; 6 the plan-only probe (measured runs
// only). Any failure returns an error after logging STATS-CHECK FAIL, and the gate stays closed.
func (h *evHarness) enterPhase(phase string) error {
	if err := h.gate.announced(phase); err != nil {
		return h.statsFail(phase, err.Error())
	}
	// The schema record's closure is fixed by the first phase entry, before any pin.
	sch := h.schemaClosure()
	if phase == "sup-base" {
		if h.beforeSupBase != nil {
			if err := h.beforeSupBase(); err != nil {
				return h.statsFail(phase, "beforeSupBase: "+err.Error())
			}
		}
	} else {
		if err := h.pinStats(phase); err != nil {
			return h.statsFail(phase, "pin: "+err.Error())
		}
		if h.afterPin != nil {
			if err := h.afterPin(phase); err != nil {
				return h.statsFail(phase, "afterPin: "+err.Error())
			}
		}
	}
	// The phase's own closure serves the completeness failures; the schema record digests the one
	// fixed union closure, so it compares equal across phases (and sides).
	clo := h.expandDependencies(h.phaseSQLs(phase))
	recs := h.collectStatsWith(phase, sch)
	for _, r := range recs {
		h.logf("%s", evRecordLine(r))
	}
	h.logStatsDiag(phase, recs)
	c, fails := h.phaseCompleteness(phase, recs, clo)
	// The union is what the schema record digested: a failure of its expansion not already named
	// by the phase's own, or a phase reaching a view or function outside it, is a failure.
	for _, f := range sch.fails {
		if !slices.Contains(fails, f) {
			fails = append(fails, "schema closure: "+f)
		}
	}
	if !evOIDsWithin(clo.views, sch.views) || !evOIDsWithin(clo.funcs, sch.funcs) {
		fails = append(fails, "the phase's statements reach a view or function outside the schema record's closure")
	}
	h.logf("%s", evCompleteLine(c))
	refFails, paired := h.compareToReference(phase, recs)
	fails = append(fails, refFails...)
	if phase == "sup-base" && h.ownBase != nil {
		for _, f := range evCompareStatsRecords(h.ownBase, recs) {
			fails = append(fails, "against this run's rel-base records: "+f)
		}
	}
	if phase == "rel-base" {
		h.ownBase = recs
	}
	// rel-final gives the designated columns' targets back once its records are taken and match,
	// before its verdict: a failed reset is part of the phase's FAIL, never after a PASS line.
	if phase == "rel-final" && len(fails) == 0 {
		if err := h.resetOverrides(h.ctx, true); err != nil {
			fails = append(fails, "statistics target reset: "+err.Error())
		}
	}
	h.logf("%s", evStatsCheckLine(phase, len(recs), fails, paired))
	if len(fails) > 0 {
		return fmt.Errorf("STATS-CHECK FAIL phase=%s: %s", phase, strings.Join(fails, " | "))
	}
	// Equality holds: the phase's gate is passed, and its body (and the probe below) may start.
	if err := h.gate.pass(phase); err != nil {
		return h.statsFail(phase, err.Error())
	}
	if !h.statsOnly {
		if err := h.planProbe(phase, recs); err != nil {
			return h.statsFail(phase, err.Error())
		}
	}
	return nil
}

// ---- cross-side comparator ----

// TestAnalyticsPlanEvidenceCompare joins two measured evidence logs. It needs no database: it reads
// UZI_EVIDENCE_COMPARE_A and _B (the logs), UZI_EVIDENCE_COMPARE_MODE (repeat or historical) and
// UZI_EVIDENCE_COMPARE_EXPECT (the commit of the export: one for repeat; the candidate's then the
// base's, comma separated, for historical). The statistics proof is checked first and is fatal;
// the side-by-side TIMING and REQUEST lines are printed only for a fully clean comparison.
func TestAnalyticsPlanEvidenceCompare(t *testing.T) {
	pa, pb := os.Getenv("UZI_EVIDENCE_COMPARE_A"), os.Getenv("UZI_EVIDENCE_COMPARE_B")
	if pa == "" && pb == "" {
		t.Skip("UZI_EVIDENCE_COMPARE_A and _B not set; this compares two measured evidence logs")
	}
	if pa == "" || pb == "" {
		t.Fatal("UZI_EVIDENCE_COMPARE_A and UZI_EVIDENCE_COMPARE_B must both be set")
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Clean(p)) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}
	expect := strings.Split(os.Getenv("UZI_EVIDENCE_COMPARE_EXPECT"), ",")
	res := evCompareEvidence(read(pa), read(pb), os.Getenv("UZI_EVIDENCE_COMPARE_MODE"), expect)
	if len(res.Failures) > 0 {
		shown := res.Failures
		if len(shown) > 20 {
			shown = append(shown[:20:20], fmt.Sprintf("... and %d more", len(res.Failures)-20))
		}
		t.Fatalf("the evidence logs are not comparable:\n  %s", strings.Join(shown, "\n  "))
	}
	for _, l := range res.Side {
		t.Log(l)
	}
}

// ---- call-site regression test ----

// evStatsFaultNullFrac changes the pg_stats null_frac of runs.fail_origin through
// pg_restore_attribute_stats (PostgreSQL 18), an injected planner-statistics drift.
func evStatsFaultNullFrac(h *evHarness) error {
	var ok bool
	err := h.evQuery(`SELECT pg_restore_attribute_stats('schemaname', current_schema()::text, 'relname', 'runs'::text, 'attname', 'fail_origin'::text, 'inherited', false,
	  'null_frac', (SELECT CASE WHEN null_frac > 0.5 THEN 0.1 ELSE 0.9 END FROM pg_stats
	                WHERE schemaname = current_schema() AND tablename = 'runs' AND attname = 'fail_origin' AND NOT inherited)::real)`, &ok)
	if err != nil {
		return fmt.Errorf("inject null_frac: %w", err)
	}
	if !ok {
		return errors.New("pg_restore_attribute_stats refused the injected null_frac")
	}
	return nil
}

// evStatsFaultRelation changes pg_class.reltuples (as real) or relpages (as integer) of runs
// through pg_restore_relation_stats.
func evStatsFaultRelation(h *evHarness, column, cast string) error {
	var ok bool
	err := h.evQuery(`SELECT pg_restore_relation_stats('schemaname', current_schema()::text, 'relname', 'runs'::text,
	  '`+column+`', (SELECT `+column+` + 1 FROM pg_class WHERE oid = to_regclass('runs'))::`+cast+`)`, &ok)
	if err != nil {
		return fmt.Errorf("inject %s: %w", column, err)
	}
	if !ok {
		return fmt.Errorf("pg_restore_relation_stats refused the injected %s", column)
	}
	return nil
}

func evCopyRecords(in []evStatsRecord) []evStatsRecord {
	out := make([]evStatsRecord, len(in))
	for i, r := range in {
		out[i] = r
		if r.Fields != nil {
			out[i].Fields = make(map[string]string, len(r.Fields))
			for k, v := range r.Fields {
				out[i].Fields[k] = v
			}
		}
	}
	return out
}

// evStatsScenario is one run of the real reliabilityEvidence with an injected fault. refs holds the
// records collected at the fault's phase before the injection: the in-process reference.
type evStatsScenario struct {
	name string
	// failPhase is the phase the check must fail in; "" means the run must succeed.
	failPhase string
	setup     func(h *evHarness, refs map[string][]evStatsRecord)
	// errContains must appear in the returned error.
	errContains string
}

// TestAnalyticsEvidenceStatsCheckLiveDB drives the real h.reliabilityEvidence() (RUNS=1) over a
// seed that carries the cross_check runs, with the in-process reference hooks: a clean run passes
// every phase, and each injected fault fails in its phase before any EXPLAIN, timing or request of
// that phase started (the phase's attempt counter is zero). It is gated like the harness
// (UZI_ANALYTICS_PLAN_EVIDENCE=1, the throwaway database marker) and needs PostgreSQL 18, whose
// pg_restore_attribute_stats and pg_restore_relation_stats inject the drift.
func TestAnalyticsEvidenceStatsCheckLiveDB(t *testing.T) {
	// The self-test must never damage a real evidence run: it reseeds (TRUNCATE users CASCADE),
	// drops the terminal-end index and runs the Reliability phases on a database of its own. It
	// never writes the operator's UZI_EVIDENCE_LOG (the harness reads the knob when it is built, so
	// it is cleared first; the tap below still sees every line), and the guard refuses the knobs of
	// a reference or measured run and a retained seed before the harness connects or migrates.
	t.Setenv("UZI_EVIDENCE_LOG", "")
	// The skip comes first: the env guard below fails, never skips, so without it an unset gate with
	// a reference knob in the environment would fail instead of skipping.
	if os.Getenv("UZI_ANALYTICS_PLAN_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PLAN_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	if err := evSelfTestEnvGuard(os.Getenv); err != nil {
		t.Fatal(err)
	}
	h := newEvidenceHarness(t)
	// Autovacuum would analyze or vacuum a covered table between a pin and its records and move
	// the statistics the check compares: the database must run with it off.
	var autovacuum string
	h.scalar(`SELECT current_setting('autovacuum')`, &autovacuum)
	if autovacuum != "off" {
		t.Fatalf("autovacuum is %q: start the throwaway PostgreSQL with -c autovacuum=off, then rerun", autovacuum)
	}
	// The self-test database is quiet by contract, so the checks of a paired run (the pin start, the
	// index build and the index drop, and the last_autovacuum/last_autoanalyze read of the pin) run
	// here too; newEvidenceHarness leaves requireQuiet off for an unpaired harness.
	h.requireQuiet = true
	t.Setenv("UZI_EVIDENCE_SPEND", "0")
	t.Setenv("UZI_EVIDENCE_RESEED", "1")
	t.Setenv("UZI_EVIDENCE_ONLY", "rel-owner-30d-harness,rel-admin-all-30d-harness,latest-owner-full,sup-owner-30d")
	t.Setenv("UZI_EVIDENCE_REL_INDEX", "")
	t.Setenv("UZI_EVIDENCE_SUPPORTING", "")
	h.runs = 1
	h.modes = []string{"custom"}
	h.simple(`SET statement_timeout = 0`)
	// The guard refused UZI_EVIDENCE_KEEP=1, so the self-test's seed is always cleaned up.
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), "DROP INDEX IF EXISTS "+evTerminalIdxName)
		_, _ = h.pool.Exec(context.Background(), `TRUNCATE users CASCADE`)
		_, _ = h.pool.Exec(context.Background(), `TRUNCATE run_usage_fold_state CASCADE`)
	})
	h.seed(false, false)
	ccSeedApply(t, os.Getenv("UZI_TEST_DATABASE_URL"))

	snapshots := func(h *evHarness, refs map[string][]evStatsRecord, phases ...string) {
		h.afterPin = func(phase string) error {
			if slices.Contains(phases, phase) {
				refs[phase] = h.collectStats(phase)
			}
			return nil
		}
	}
	inject := func(phase string, fault func(h *evHarness) error) func(h *evHarness, refs map[string][]evStatsRecord) {
		return func(h *evHarness, refs map[string][]evStatsRecord) {
			snapshots(h, refs, phase)
			prev := h.afterPin
			h.afterPin = func(p string) error {
				if err := prev(p); err != nil {
					return err
				}
				if p == phase {
					return fault(h)
				}
				return nil
			}
		}
	}
	scenarios := []evStatsScenario{
		{name: "clean"},
		{name: "rel-base pg_stats change", failPhase: "rel-base", setup: inject("rel-base", evStatsFaultNullFrac), errContains: "table/runs field pg_stats_full_md5 differs"},
		{name: "rel-base reltuples change", failPhase: "rel-base", setup: inject("rel-base", func(h *evHarness) error { return evStatsFaultRelation(h, "reltuples", "real") }), errContains: "table/runs field reltuples differs"},
		{name: "rel-base relpages change", failPhase: "rel-base", setup: inject("rel-base", func(h *evHarness) error { return evStatsFaultRelation(h, "relpages", "integer") }), errContains: "table/runs field relpages differs"},
		{name: "rel-base reference record removed", failPhase: "rel-base", errContains: "record extra locally", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			h.refFor = func(phase string, local []evStatsRecord) []evStatsRecord {
				cp := evCopyRecords(local)
				if phase == "rel-base" {
					cp = slices.DeleteFunc(cp, func(r evStatsRecord) bool { return r.Kind == evKindTable && r.Name == "runs" })
				}
				return cp
			}
		}},
		{name: "rel-base errored reference record", failPhase: "rel-base", errContains: "reference record table/runs errored", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			h.refFor = func(phase string, local []evStatsRecord) []evStatsRecord {
				cp := evCopyRecords(local)
				if phase == "rel-base" {
					for i := range cp {
						if cp[i].Kind == evKindTable && cp[i].Name == "runs" {
							cp[i].Err, cp[i].Fields = "injected reference error", nil
						}
					}
				}
				return cp
			}
		}},
		{name: "rel-base errored local record", failPhase: "rel-base", errContains: "local record table/runs errored", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			h.collectFault = func(kind, name string) error {
				if kind == evKindTable && name == "runs" {
					return errors.New("injected collection fault")
				}
				return nil
			}
		}},
		{name: "rel-base omitted dependency", failPhase: "rel-base", errContains: "table run_usage is read by the phase's statements but is not on the covered list", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			// run_usage is reached only through the run_usage_model_totals view: the omission is
			// caught by the view expansion, before any EXPLAIN.
			h.covered = slices.DeleteFunc(slices.Clone(evCoveredTables), func(s string) bool { return s == "run_usage" })
		}},
		{name: "rel-base covered table outside the statements dropped", failPhase: "rel-base", errContains: "STATS-COMPLETE tables", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			// recovery_custody_holds is written by the landable step but read by no phase's statements
			// (nor by a view they reach): neither closure names it and the in-process reference lacks
			// its record too, so only the static completeness check against the compiled-in covered
			// list sees it is gone.
			h.covered = slices.DeleteFunc(slices.Clone(evCoveredTables), func(s string) bool { return s == "recovery_custody_holds" })
		}},
		{name: "rel-idx stats change", failPhase: "rel-idx", setup: inject("rel-idx", evStatsFaultNullFrac), errContains: "table/runs field pg_stats_full_md5 differs"},
		{name: "sup-base drift", failPhase: "sup-base", errContains: "table/runs field pg_stats_full_md5 differs", setup: func(h *evHarness, refs map[string][]evStatsRecord) {
			h.beforeSupBase = func() error {
				refs["sup-base"] = h.collectStats("sup-base")
				return evStatsFaultNullFrac(h)
			}
		}},
		{name: "sup-base drift the reference shares", failPhase: "sup-base", errContains: "against this run's rel-base records: table/runs field pg_stats_full_md5 differs", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			// The reference is this run's own drifted sup-base records, so the reference comparison
			// passes and only the comparison with this run's rel-base records sees the drift.
			h.beforeSupBase = func() error { return evStatsFaultNullFrac(h) }
		}},
		{name: "rel-final statistics target reset failure", failPhase: "rel-final", errContains: "statistics target reset: reset of runs.issue_description: injected reset fault", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			// The reset after the rel-final check fails: the phase fails, and no
			// "STATS-OVERRIDES reset" line claims the targets were given back.
			h.resetFault = func(table string) error {
				if table == "runs" {
					return errors.New("injected reset fault")
				}
				return nil
			}
		}},
		{name: "rel-final stats change", failPhase: "rel-final", setup: inject("rel-final", evStatsFaultNullFrac), errContains: "table/runs field pg_stats_full_md5 differs"},
	}
	order := []string{"rel-base", "sup-base", "rel-idx", "rel-final"}
	// The pin connection's cleanups belong to this test, not to the first scenario's subtest.
	if _, err := h.pinConnection(); err != nil {
		t.Fatal(err)
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			refs := map[string][]evStatsRecord{}
			var tap []string
			h.t = t
			h.tap = &tap
			h.gate, h.ownBase, h.phaseStmts, h.schemaClo = evGate{}, nil, nil, nil
			h.afterPin, h.beforeSupBase, h.refFor, h.collectFault, h.covered, h.resetFault = nil, nil, nil, nil, nil, nil
			if sc.setup != nil {
				sc.setup(h, refs)
			}
			if h.refFor == nil {
				// The in-process reference: the records collected before the injection, or the run's
				// own records for a phase nothing was injected into.
				h.refFor = func(phase string, local []evStatsRecord) []evStatsRecord {
					if r, ok := refs[phase]; ok {
						return evCopyRecords(r)
					}
					return evCopyRecords(local)
				}
			}
			err := h.reliabilityEvidence()
			log := strings.Join(tap, "\n")
			if len(h.gate.violations) != 0 {
				t.Errorf("EXPLAINs, timings or requests started before their phase's gate passed: %v", h.gate.violations)
			}
			if sc.failPhase == "" {
				if err != nil {
					t.Fatalf("clean run failed: %v", err)
				}
				for _, p := range []string{"rel-base", "sup-base", "rel-idx"} {
					if h.gate.attempts[p] == 0 {
						t.Errorf("phase %s ran no EXPLAIN, timing or request in a clean run", p)
					}
				}
				if !strings.Contains(log, "STATS-CHECK PASS phase=rel-final") {
					t.Errorf("no STATS-CHECK PASS for rel-final in the log")
				}
				h.logRunComplete(false)
				if !strings.Contains(strings.Join(tap, "\n"), "EVIDENCE-RUN COMPLETE") {
					t.Error("a clean run must log the completion marker")
				}
				return
			}
			if err == nil {
				t.Fatalf("a fault in %s must fail the run", sc.failPhase)
			}
			if !strings.Contains(err.Error(), "STATS-CHECK FAIL phase="+sc.failPhase) || !strings.Contains(err.Error(), sc.errContains) {
				t.Errorf("error %q does not name phase %s and %q", err, sc.failPhase, sc.errContains)
			}
			// The phase's own check must name the failure: the schema-closure copy of it (prefixed and
			// added only when the phase's own list lacks it) alone does not count.
			if strings.Count(err.Error(), sc.errContains) <= strings.Count(err.Error(), "schema closure: "+sc.errContains) {
				t.Errorf("error %q names %q only through the schema closure, not through the phase's own check", err, sc.errContains)
			}
			// The fault must be caught by the comparison, not masquerade as a failing injection,
			// pin or hook: those errors carry these prefixes.
			for _, masked := range []string{"afterPin:", "beforeSupBase:", "pin:"} {
				if strings.Contains(err.Error(), masked) {
					t.Errorf("the failure is a %q error, not the intended check: %v", masked, err)
				}
			}
			if !strings.Contains(log, "STATS-CHECK FAIL phase="+sc.failPhase) {
				t.Errorf("no STATS-CHECK FAIL line for %s in the log", sc.failPhase)
			}
			if strings.Contains(log, "STATS-CHECK PASS phase="+sc.failPhase) {
				t.Errorf("a failing phase %s also logged PASS", sc.failPhase)
			}
			if n := h.gate.attempts[sc.failPhase]; n != 0 {
				t.Errorf("phase %s started %d EXPLAINs, timings or requests before its check failed", sc.failPhase, n)
			}
			for _, p := range order[:slices.Index(order, sc.failPhase)] {
				if h.gate.attempts[p] == 0 {
					t.Errorf("earlier phase %s ran nothing", p)
				}
			}
			// The caller fails the test on this error, so no completion marker follows it.
			h.logRunComplete(true)
			if strings.Contains(strings.Join(tap, "\n"), "EVIDENCE-RUN COMPLETE") {
				t.Error("a failed run must not log the completion marker")
			}
		})
	}

	// The settle logic of assertQuiescent, against a second session B of the same database. Every
	// case rolls B back before it ends, so the next one starts on a quiet database.
	openHolder := func(t *testing.T) (*pgx.Conn, int64) {
		t.Helper()
		c, err := pgx.Connect(h.ctx, os.Getenv("UZI_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatalf("second session: %v", err)
		}
		t.Cleanup(func() {
			_, _ = c.Exec(context.Background(), `ROLLBACK`, pgx.QueryExecModeSimpleProtocol)
			_ = c.Close(context.Background())
		})
		var pid int64
		if err := c.QueryRow(h.ctx, `SELECT pg_backend_pid()`, pgx.QueryExecModeSimpleProtocol).Scan(&pid); err != nil {
			t.Fatalf("second session pid: %v", err)
		}
		return c, pid
	}
	t.Run("a snapshot released within the settle passes after waiting for it", func(t *testing.T) {
		h.t = t
		const hold = 200 * time.Millisecond
		b, _ := openHolder(t)
		for _, sql := range []string{`BEGIN ISOLATION LEVEL REPEATABLE READ`, `SELECT 1`} {
			if _, err := b.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("second session %s: %v", sql, err)
			}
		}
		committed := make(chan error, 1)
		start := time.Now()
		go func() {
			time.Sleep(hold)
			_, err := b.Exec(h.ctx, `COMMIT`, pgx.QueryExecModeSimpleProtocol)
			committed <- err
		}()
		err := h.assertQuiescent("while a snapshot is released")
		took := time.Since(start)
		if cerr := <-committed; cerr != nil {
			t.Fatalf("second session COMMIT: %v", cerr)
		}
		if err != nil {
			t.Fatalf("a snapshot released after %s must settle: %v", hold, err)
		}
		if took < hold {
			t.Errorf("assertQuiescent returned after %s, before the snapshot was released at %s: it did not see the holder", took, hold)
		}
	})
	t.Run("a snapshot that outlasts the settle fails naming the holder", func(t *testing.T) {
		h.t = t
		b, pid := openHolder(t)
		for _, sql := range []string{`BEGIN ISOLATION LEVEL REPEATABLE READ`, `SELECT 1`} {
			if _, err := b.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("second session %s: %v", sql, err)
			}
		}
		start := time.Now()
		err := h.assertQuiescent("while a snapshot is held")
		took := time.Since(start)
		if err == nil {
			t.Fatal("a snapshot held past the settle must fail the check")
		}
		for _, want := range []string{"still hold a snapshot", fmt.Sprintf("pid=%d ", pid)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
		if took < evQuiescentSettle {
			t.Errorf("assertQuiescent failed after %s, before the %s settle", took, evQuiescentSettle)
		}
	})
	t.Run("a transaction id fails at once naming the holder", func(t *testing.T) {
		h.t = t
		b, pid := openHolder(t)
		for _, sql := range []string{`BEGIN`, `SELECT pg_current_xact_id()`} {
			if _, err := b.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("second session %s: %v", sql, err)
			}
		}
		start := time.Now()
		err := h.assertQuiescent("while an xid is held")
		took := time.Since(start)
		if err == nil {
			t.Fatal("a transaction id held by another backend must fail the check")
		}
		for _, want := range []string{"hold an xid", fmt.Sprintf("pid=%d ", pid)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
		if took >= time.Second {
			t.Errorf("an xid holder must fail without waiting for the settle, took %s", took)
		}
	})
	t.Run("a snapshot that began before the bound fails at once even if it is released within the settle", func(t *testing.T) {
		h.t = t
		b, pid := openHolder(t)
		for _, sql := range []string{`BEGIN ISOLATION LEVEL REPEATABLE READ`, `SELECT 1`} {
			if _, err := b.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("second session %s: %v", sql, err)
			}
		}
		var since string
		h.scalar(`SELECT clock_timestamp()::text`, &since)
		committed := make(chan error, 1)
		go func() {
			time.Sleep(200 * time.Millisecond)
			_, err := b.Exec(h.ctx, `COMMIT`, pgx.QueryExecModeSimpleProtocol)
			committed <- err
		}()
		err := h.assertQuiescentSince("after the writes", since)
		if cerr := <-committed; cerr != nil {
			t.Fatalf("second session COMMIT: %v", cerr)
		}
		if err == nil || !strings.Contains(err.Error(), "overlapped the writes") || !strings.Contains(err.Error(), fmt.Sprintf("pid=%d ", pid)) {
			t.Errorf("a holder older than the bound must fail naming itself, got %v", err)
		}
		// A holder that begins after the bound may still settle.
		b2, _ := openHolder(t)
		for _, sql := range []string{`BEGIN ISOLATION LEVEL REPEATABLE READ`, `SELECT 1`} {
			if _, err := b2.Exec(h.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("second session %s: %v", sql, err)
			}
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			_, err := b2.Exec(h.ctx, `COMMIT`, pgx.QueryExecModeSimpleProtocol)
			committed <- err
		}()
		err = h.assertQuiescentSince("after the writes", since)
		if cerr := <-committed; cerr != nil {
			t.Fatalf("second session COMMIT: %v", cerr)
		}
		if err != nil {
			t.Errorf("a snapshot that began after the bound and was released within the settle must pass: %v", err)
		}
	})
}
