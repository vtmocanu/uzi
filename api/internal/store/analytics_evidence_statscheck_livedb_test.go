//go:build analyticsevidence

package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

// assertQuiescent proves nothing but the harness connection can have written: no other backend of
// this database holds a transaction id or snapshot, and no replication slot or prepared
// transaction exists.
func (h *evHarness) assertQuiescent(when string) error {
	var busy, slots, prepared int64
	err := h.evQuery(`SELECT (SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
	                         AND (backend_xmin IS NOT NULL OR backend_xid IS NOT NULL)),
	                        (SELECT count(*) FROM pg_replication_slots), (SELECT count(*) FROM pg_prepared_xacts)`, &busy, &slots, &prepared)
	if err != nil {
		return fmt.Errorf("quiescence %s: %w", when, err)
	}
	if busy != 0 || slots != 0 || prepared != 0 {
		return fmt.Errorf("the database is not quiescent %s: %d other backends hold an xid or xmin, %d replication slots, %d prepared transactions", when, busy, slots, prepared)
	}
	return nil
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
	h.t.Cleanup(func() { h.resetOverrides(context.Background(), false) })
	if _, err := c.Exec(h.ctx, `SET statement_timeout = 0`, pgx.QueryExecModeSimpleProtocol); err != nil {
		return nil, fmt.Errorf("pin connection: %w", err)
	}
	h.pin = p
	return p, nil
}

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
	h.logf("PIN %s rows=%d blocks=%d target=%d scanned=%d/%d sample=%d", table, rows, blocks, eff, info.scanned, info.pages, info.sample)
	return nil
}

// pinStats is evPinStats: analyze every covered table to a full sample and prove it.
func (h *evHarness) pinStats(phase string) error {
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
func (h *evHarness) resetOverrides(ctx context.Context, log bool) {
	if h.pin == nil {
		return
	}
	for _, t := range evCoveredTables {
		col := evDesignatedColumn[t]
		if col == "" {
			continue
		}
		_, err := h.pin.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET STATISTICS DEFAULT", pgx.Identifier{t}.Sanitize(), pgx.Identifier{col}.Sanitize()), pgx.QueryExecModeSimpleProtocol)
		if err != nil && log {
			h.logf("STATS-OVERRIDES reset of %s.%s failed: %v", t, col, err)
		}
	}
	if log {
		h.logf("STATS-OVERRIDES reset")
	}
}

// ---- records ----

// evTableRecordSQL builds one table record as a jsonb object of text values. @TBL@ is the quoted
// table, @LIT@ the table name as a literal and @PK@ the row-identity expression over the alias x.
const evTableRecordSQL = `SELECT jsonb_build_object(
 'reltuples', c.reltuples::text,
 'relpages', c.relpages::text,
 'relallvisible', c.relallvisible::text,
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
 'pg_stats_ext_md5', (SELECT coalesce(md5(string_agg(e::text, E'\n' ORDER BY e.statistics_name)), 'none')
     FROM pg_stats_ext e WHERE e.schemaname = current_schema() AND e.tablename = @LIT@),
 'pg_stats_ext_exprs_rows', (SELECT count(*) FROM pg_stats_ext_exprs x WHERE x.schemaname = current_schema() AND x.tablename = @LIT@)::text,
 'pg_stats_ext_exprs_md5', (SELECT coalesce(md5(string_agg(x::text, E'\n' ORDER BY x.statistics_name, x.expr)), 'none')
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
 'oid_rank', (SELECT count(*) FROM pg_index i2 WHERE i2.indrelid = i.indrelid AND i2.indexrelid <= i.indexrelid)::text,
 'def_md5', md5(pg_get_indexdef(c.oid) || ' valid=' || i.indisvalid::text || ' ready=' || i.indisready::text),
 'target_overrides', coalesce((SELECT string_agg(a.attname::text || '=' || a.attstattarget::text, ',' ORDER BY a.attnum) FROM pg_attribute a
     WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attstattarget IS NOT NULL AND a.attstattarget <> -1), ''),
 'expr_stats_md5', (SELECT coalesce(md5(string_agg(s::text, E'\n' ORDER BY s.attname, s.inherited)), 'none')
     FROM pg_stats s WHERE s.schemaname = current_schema() AND s.tablename = c.relname::text)
)::text FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid WHERE c.oid = to_regclass(@LIT@)`

// evSchemaRecordSQL digests the application views and functions (definition, volatility, cost) of
// the current schema, leaving out extension-owned functions.
const evSchemaRecordSQL = `SELECT jsonb_build_object(
 'views_rows', (SELECT count(*) FROM pg_class c WHERE c.relnamespace = to_regnamespace(current_schema()) AND c.relkind IN ('v', 'm'))::text,
 'views_md5', (SELECT coalesce(md5(string_agg(c.relname::text || ':' || c.relkind::text || ':' || pg_get_viewdef(c.oid, true), E'\n' ORDER BY c.relname)), 'none')
     FROM pg_class c WHERE c.relnamespace = to_regnamespace(current_schema()) AND c.relkind IN ('v', 'm')),
 'functions_rows', (SELECT count(*) FROM pg_proc p WHERE p.pronamespace = to_regnamespace(current_schema()) AND p.prokind = 'f'
     AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'))::text,
 'functions_md5', (SELECT coalesce(md5(string_agg(p.proname::text || '(' || pg_get_function_identity_arguments(p.oid) || '):' || p.provolatile::text || ':' || p.procost::text || ':' || p.proparallel::text || ':' || pg_get_functiondef(p.oid),
     E'\n' ORDER BY p.proname, pg_get_function_identity_arguments(p.oid))), 'none')
     FROM pg_proc p WHERE p.pronamespace = to_regnamespace(current_schema()) AND p.prokind = 'f'
     AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'))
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
    OR name IN ('work_mem', 'hash_mem_multiplier', 'max_worker_processes', 'default_statistics_target', 'server_version_num', 'block_size')`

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

// collectStats reads every record of a phase. A record that cannot be read is recorded with its
// error rather than dropped, so it fails the phase check instead of vanishing.
func (h *evHarness) collectStats(phase string) []evStatsRecord {
	var out []evStatsRecord
	add := func(kind, name string, fields map[string]string, err error) {
		r := evStatsRecord{Phase: phase, Kind: kind, Name: name}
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
	f, err := h.recordJSON(evSchemaRecordSQL)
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

// expandDependencies holds every relation the statements read to the covered list: views are
// expanded recursively through pg_depend and pg_rewrite, and the functions the statements and the
// views call are followed into their bodies when they are SQL functions. It returns the failures.
func (h *evHarness) expandDependencies(sqls []string) []string {
	var fails []string
	covered := h.coveredTables()
	var rels []string
	var funcs []int64
	seenRel, seenFn, seenCall := map[string]bool{}, map[int64]bool{}, map[string]bool{}
	enqueue := func(sql string) {
		rels = append(rels, evSQLDeps(sql)...)
		for _, call := range evSQLCalls(sql) {
			if seenCall[call] {
				continue
			}
			seenCall[call] = true
			oids, err := h.evStrings(`SELECT p.oid::text FROM pg_proc p WHERE p.proname = ` + evQuoteLit(call) + ` AND p.pronamespace = to_regnamespace(current_schema())`)
			if err != nil {
				fails = append(fails, fmt.Sprintf("function lookup %s: %v", call, err))
				continue
			}
			for _, o := range oids {
				var oid int64
				if _, err := fmt.Sscan(o, &oid); err == nil {
					funcs = append(funcs, oid)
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
			var src, lang string
			if err := h.evQuery(fmt.Sprintf(`SELECT p.prosrc, l.lanname::text FROM pg_proc p JOIN pg_language l ON l.oid = p.prolang WHERE p.oid = %d`, oid), &src, &lang); err != nil {
				fails = append(fails, fmt.Sprintf("function %d: %v", oid, err))
				continue
			}
			if lang == "sql" {
				enqueue(src)
			}
			continue
		}
		name := rels[len(rels)-1]
		rels = rels[:len(rels)-1]
		if seenRel[name] || slices.Contains(evCatalogRelations, name) {
			continue
		}
		seenRel[name] = true
		var kind string
		var oid int64
		err := h.evQuery(`SELECT c.relkind::text, c.oid::bigint FROM pg_class c WHERE c.oid = to_regclass(`+evQuoteLit(name)+`)`, &kind, &oid)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			fails = append(fails, fmt.Sprintf("relation %s does not exist", name))
			continue
		case err != nil:
			fails = append(fails, fmt.Sprintf("relation %s: %v", name, err))
			continue
		}
		switch kind {
		case "r", "p":
			if !slices.Contains(covered, name) {
				fails = append(fails, fmt.Sprintf("table %s is read by the phase's statements but is not on the covered list", name))
			}
		case "v", "m":
			base, err := h.evStrings(fmt.Sprintf(`SELECT DISTINCT dc.relname::text FROM pg_rewrite r
			 JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_class'::regclass
			 JOIN pg_class dc ON dc.oid = d.refobjid WHERE r.ev_class = %d AND d.refobjid <> r.ev_class AND dc.relnamespace = to_regnamespace(current_schema())`, oid))
			if err != nil {
				fails = append(fails, fmt.Sprintf("view %s dependencies: %v", name, err))
				continue
			}
			rels = append(rels, base...)
			fns, err := h.evStrings(fmt.Sprintf(`SELECT DISTINCT p.oid::text FROM pg_rewrite r
			 JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid AND d.refclassid = 'pg_proc'::regclass
			 JOIN pg_proc p ON p.oid = d.refobjid WHERE r.ev_class = %d AND p.pronamespace = to_regnamespace(current_schema())`, oid))
			if err != nil {
				fails = append(fails, fmt.Sprintf("view %s functions: %v", name, err))
				continue
			}
			for _, o := range fns {
				var f int64
				if _, err := fmt.Sscan(o, &f); err == nil {
					funcs = append(funcs, f)
				}
			}
		default:
			fails = append(fails, fmt.Sprintf("relation %s has the unexpected kind %q", name, kind))
		}
	}
	return fails
}

// phaseCompleteness is step 3 of the phase entry: the statements' dependencies and the records are
// complete. It returns the STATS-COMPLETE content and the failures.
func (h *evHarness) phaseCompleteness(phase string, recs []evStatsRecord) (evStatsComplete, []string) {
	tables := h.coveredTables()
	idx, err := h.pgIndexNames(tables)
	var fails []string
	if err != nil {
		fails = append(fails, "index list: "+err.Error())
	}
	c := evStatsComplete{Phase: phase, Tables: slices.Clone(tables), Indexes: idx}
	seen := map[string]bool{}
	var sqls []string
	for _, st := range h.phaseStmts[phase] {
		if !seen[st.sql] {
			seen[st.sql] = true
			sqls = append(sqls, st.sql)
		}
	}
	fails = append(fails, h.expandDependencies(sqls)...)
	fails = append(fails, evStaticCompleteness(recs, c)...)
	return c, fails
}

// compareToReference is step 4: equality of the records with the reference's. paired is false when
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
		_ = exec("DEALLOCATE ALL")
		_ = exec("RESET plan_cache_mode")
	}()
	if err := exec(fmt.Sprintf("SET plan_cache_mode = force_%s_plan", mode)); err != nil {
		return nil, err
	}
	if err := exec("DEALLOCATE ALL"); err != nil {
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

// enterPhase is the gate every Reliability phase passes before any EXPLAIN, timing or request of
// its body runs. Steps in order: 1 pin (sup-base re-records without a pin); 2 the afterPin hook;
// 3 collect and log the records; 4 dependency and record completeness; 5 equality with the
// reference (sup-base also with this run's own rel-base records); 6 the plan-only probe (measured
// runs only). Any failure returns an error after logging STATS-CHECK FAIL.
func (h *evHarness) enterPhase(phase string) error {
	h.phase = phase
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
	recs := h.collectStats(phase)
	for _, r := range recs {
		h.logf("%s", evRecordLine(r))
	}
	h.logStatsDiag(phase, recs)
	c, fails := h.phaseCompleteness(phase, recs)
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
	h.logf("%s", evStatsCheckLine(phase, len(recs), fails, paired))
	if len(fails) > 0 {
		return fmt.Errorf("STATS-CHECK FAIL phase=%s: %s", phase, strings.Join(fails, " | "))
	}
	if !h.statsOnly {
		if err := h.planProbe(phase, recs); err != nil {
			return h.statsFail(phase, err.Error())
		}
	}
	if phase == "rel-final" {
		h.resetOverrides(h.ctx, true)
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
	h := newEvidenceHarness(t)
	t.Setenv("UZI_EVIDENCE_SPEND", "0")
	t.Setenv("UZI_EVIDENCE_RESEED", "1")
	t.Setenv("UZI_EVIDENCE_ONLY", "rel-owner-30d-harness,rel-admin-all-30d-harness,latest-owner-full,sup-owner-30d")
	t.Setenv("UZI_EVIDENCE_REL_INDEX", "")
	t.Setenv("UZI_EVIDENCE_SUPPORTING", "")
	h.runs = 1
	h.modes = []string{"custom"}
	h.simple(`SET statement_timeout = 0`)
	if os.Getenv("UZI_EVIDENCE_KEEP") != "1" {
		t.Cleanup(func() {
			_, _ = h.pool.Exec(context.Background(), "DROP INDEX IF EXISTS "+evTerminalIdxName)
			_, _ = h.pool.Exec(context.Background(), `TRUNCATE users CASCADE`)
			_, _ = h.pool.Exec(context.Background(), `TRUNCATE run_usage_fold_state CASCADE`)
		})
	}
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
		{name: "rel-base pg_stats change", failPhase: "rel-base", setup: inject("rel-base", evStatsFaultNullFrac), errContains: "pg_stats"},
		{name: "rel-base reltuples change", failPhase: "rel-base", setup: inject("rel-base", func(h *evHarness) error { return evStatsFaultRelation(h, "reltuples", "real") }), errContains: "reltuples"},
		{name: "rel-base relpages change", failPhase: "rel-base", setup: inject("rel-base", func(h *evHarness) error { return evStatsFaultRelation(h, "relpages", "integer") }), errContains: "relpages"},
		{name: "rel-base reference record removed", failPhase: "rel-base", errContains: "record extra locally", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			h.refFor = func(phase string, local []evStatsRecord) []evStatsRecord {
				cp := evCopyRecords(local)
				if phase == "rel-base" {
					cp = slices.DeleteFunc(cp, func(r evStatsRecord) bool { return r.Kind == evKindTable && r.Name == "runs" })
				}
				return cp
			}
		}},
		{name: "rel-base errored reference record", failPhase: "rel-base", errContains: "errored", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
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
		{name: "rel-base errored local record", failPhase: "rel-base", errContains: "errored", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			h.collectFault = func(kind, name string) error {
				if kind == evKindTable && name == "runs" {
					return errors.New("injected collection fault")
				}
				return nil
			}
		}},
		{name: "rel-base omitted dependency", failPhase: "rel-base", errContains: "run_usage", setup: func(h *evHarness, _ map[string][]evStatsRecord) {
			// run_usage is reached only through the run_usage_model_totals view: the omission is
			// caught by the view expansion, before any EXPLAIN.
			h.covered = slices.DeleteFunc(slices.Clone(evCoveredTables), func(s string) bool { return s == "run_usage" })
		}},
		{name: "rel-idx stats change", failPhase: "rel-idx", setup: inject("rel-idx", evStatsFaultNullFrac), errContains: "pg_stats"},
		{name: "sup-base drift", failPhase: "sup-base", errContains: "pg_stats", setup: func(h *evHarness, refs map[string][]evStatsRecord) {
			h.beforeSupBase = func() error {
				refs["sup-base"] = h.collectStats("sup-base")
				return evStatsFaultNullFrac(h)
			}
		}},
		{name: "rel-final stats change", failPhase: "rel-final", setup: inject("rel-final", evStatsFaultNullFrac), errContains: "pg_stats"},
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
			h.attempts, h.phase, h.ownBase, h.phaseStmts = map[string]int{}, "", nil, nil
			h.afterPin, h.beforeSupBase, h.refFor, h.collectFault, h.covered = nil, nil, nil, nil, nil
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
			if sc.failPhase == "" {
				if err != nil {
					t.Fatalf("clean run failed: %v", err)
				}
				for _, p := range []string{"rel-base", "sup-base", "rel-idx"} {
					if h.attempts[p] == 0 {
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
			if !strings.Contains(log, "STATS-CHECK FAIL phase="+sc.failPhase) {
				t.Errorf("no STATS-CHECK FAIL line for %s in the log", sc.failPhase)
			}
			if strings.Contains(log, "STATS-CHECK PASS phase="+sc.failPhase) {
				t.Errorf("a failing phase %s also logged PASS", sc.failPhase)
			}
			if n := h.attempts[sc.failPhase]; n != 0 {
				t.Errorf("phase %s started %d EXPLAINs, timings or requests before its check failed", sc.failPhase, n)
			}
			for _, p := range order[:slices.Index(order, sc.failPhase)] {
				if h.attempts[p] == 0 {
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
}
