//go:build analyticsevidence

package handler

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Focused tests of the evidence harness's own helpers (issue #4805). The DB-free ones carry no env
// gate; the LiveDB ones need only UZI_TEST_DATABASE_URL, not the opt-in flag or the retained seed.

const (
	pcEvidenceFile = "analytics_precomputed_evidence_livedb_test.go"
	pcUnitFile     = "analytics_precomputed_evidence_unit_livedb_test.go"
	pcMainTest     = "TestAnalyticsPrecomputeEvidenceLiveDB"
)

func pcWantTime(t *testing.T) time.Time {
	t.Helper()
	want, err := time.Parse(time.RFC3339, pcNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	return want
}

func TestPcSnapshotReads(t *testing.T) {
	want := pcWantTime(t)
	valid := `{"series":[],"snapshot":{"generated_at":"` + pcNowRFC + `","stale":false}}`
	invalid := map[string]string{
		"missing snapshot":            `{"series":[]}`,
		"null snapshot":               `{"snapshot":null}`,
		"snapshot without stale":      `{"snapshot":{"generated_at":"` + pcNowRFC + `"}}`,
		"stale null":                  `{"snapshot":{"generated_at":"` + pcNowRFC + `","stale":null}}`,
		"stale true":                  `{"snapshot":{"generated_at":"` + pcNowRFC + `","stale":true}}`,
		"missing generated_at":        `{"snapshot":{"stale":false}}`,
		"generated_at null":           `{"snapshot":{"generated_at":null,"stale":false}}`,
		"generated_at unparsed":       `{"snapshot":{"generated_at":"yesterday","stale":false}}`,
		"wrong generated_at":          `{"snapshot":{"generated_at":"2026-11-20T11:00:00Z","stale":false}}`,
		"not json":                    `<html>`,
		"top-level Snapshot only":     `{"Snapshot":{"generated_at":"` + pcNowRFC + `","stale":false}}`,
		"inner Stale misnamed":        `{"snapshot":{"generated_at":"` + pcNowRFC + `","Stale":false}}`,
		"inner Generated_At misnamed": `{"snapshot":{"Generated_At":"` + pcNowRFC + `","stale":false}}`,
	}
	for name, body := range invalid {
		t.Run(name, func(t *testing.T) {
			res := pcSnapshotReads(func() pcReq {
				return pcReq{status: http.StatusOK, body: body, dur: time.Millisecond}
			}, 1, want)
			if len(res.durs) != 0 {
				t.Errorf("durations = %v, want none: an invalid body must not be timed", res.durs)
			}
			if len(res.errs) != 1 {
				t.Errorf("errs = %v, want exactly one", res.errs)
			}
			if res.counts["200"] != 1 {
				t.Errorf("counts = %v, want the 200 counted", res.counts)
			}
		})
	}
	t.Run("valid", func(t *testing.T) {
		res := pcSnapshotReads(func() pcReq {
			return pcReq{status: http.StatusOK, body: valid, dur: 3 * time.Millisecond}
		}, 1, want)
		if len(res.errs) != 0 {
			t.Fatalf("errs = %v, want none", res.errs)
		}
		if len(res.durs) != 1 || res.durs[0] != 3*time.Millisecond || res.size != len(valid) {
			t.Errorf("durs = %v size = %d, want one 3ms read of %d bytes", res.durs, res.size, len(valid))
		}
	})
	t.Run("non-200 is counted, not validated", func(t *testing.T) {
		res := pcSnapshotReads(func() pcReq {
			return pcReq{status: http.StatusServiceUnavailable, body: "busy"}
		}, 2, want)
		if res.counts["503-busy"] != 2 || len(res.durs) != 0 || len(res.errs) != 0 {
			t.Errorf("got counts=%v durs=%v errs=%v", res.counts, res.durs, res.errs)
		}
	})
}

func pcParse(t *testing.T, name string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return f
}

func pcFindFunc(t *testing.T, f *ast.File, name string) *ast.FuncDecl {
	t.Helper()
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == name {
			return fd
		}
	}
	t.Fatalf("func %s not found", name)
	return nil
}

func pcIsCallTo(n ast.Node, name string) bool {
	c, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := c.Fun.(*ast.Ident)
	return ok && id.Name == name
}

func TestPcSnapshotReadsWiring(t *testing.T) {
	fd := pcFindFunc(t, pcParse(t, pcEvidenceFile), pcMainTest)
	var loop *ast.RangeStmt
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if rs, ok := n.(*ast.RangeStmt); ok && loop == nil {
			if id, ok := rs.X.(*ast.Ident); ok && id.Name == "snapPaths" {
				loop = rs
			}
		}
		return true
	})
	if loop == nil {
		t.Fatal("no range over snapPaths in " + pcMainTest)
	}
	reads, appends, errsLoopReports := 0, 0, false
	ast.Inspect(loop.Body, func(n ast.Node) bool {
		switch {
		case pcIsCallTo(n, "pcSnapshotReads"):
			reads++
		case pcIsCallTo(n, "append"):
			appends++
		}
		if rs, ok := n.(*ast.RangeStmt); ok {
			if sel, ok := rs.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "errs" {
				ast.Inspect(rs.Body, func(m ast.Node) bool {
					if c, ok := m.(*ast.CallExpr); ok {
						if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Errorf" {
							if id, ok := s.X.(*ast.Ident); ok && id.Name == "t" {
								errsLoopReports = true
							}
						}
					}
					return true
				})
			}
		}
		return true
	})
	if reads != 1 {
		t.Errorf("the snapshot-read loop calls pcSnapshotReads %d times, want 1", reads)
	}
	if appends != 0 {
		t.Errorf("the snapshot-read loop calls append %d times: durations must come only from pcSnapshotReads, which validates the body first", appends)
	}
	if !errsLoopReports {
		t.Error("the snapshot-read loop does not range over the result's errs calling t.Errorf: invalid bodies would pass silently")
	}
}

// pcFakeRow and pcFakeQuerier script the preflight's three queries without a database.
type pcFakeRow struct{ scan func(dest ...any) error }

func (r pcFakeRow) Scan(dest ...any) error { return r.scan(dest...) }

type pcFakeQuerier struct {
	t      *testing.T
	sqls   []string
	args   [][]any // the bind arguments of each query, parallel to sqls
	script []func(dest ...any) error
}

func (q *pcFakeQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	q.sqls = append(q.sqls, sql)
	q.args = append(q.args, args)
	i := len(q.sqls) - 1
	if i >= len(q.script) {
		q.t.Fatalf("unscripted query %d: %s", i+1, sql)
	}
	return pcFakeRow{scan: q.script[i]}
}

func pcScanInt(v int64) func(dest ...any) error {
	return func(dest ...any) error {
		switch p := dest[0].(type) {
		case *int:
			*p = int(v)
		case *int64:
			*p = v
		default:
			return errors.New("unexpected scan target")
		}
		return nil
	}
}

func pcAssertOrder(t *testing.T, sqls []string, wants ...string) {
	t.Helper()
	if len(sqls) != len(wants) {
		t.Fatalf("ran %d queries, want %d: %q", len(sqls), len(wants), sqls)
	}
	for i, w := range wants {
		if !strings.Contains(sqls[i], w) {
			t.Errorf("query %d = %q, want it to contain %q", i+1, sqls[i], w)
		}
	}
}

func TestPcPreflightCheck(t *testing.T) {
	ctx := context.Background()
	// These cases script the unset-variable path: a run marker exported for a real harness run must
	// not change what they count.
	t.Setenv(pcRunMarkerEnv, "")
	t.Run("owner absent", func(t *testing.T) {
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{
			pcScanInt(1), pcScanInt(120000), func(...any) error { return pgx.ErrNoRows },
		}}
		_, _, err := pcPreflightCheck(ctx, q)
		if err == nil || !strings.Contains(err.Error(), "evid-0001@e2e") || !strings.Contains(err.Error(), "UZI_EVIDENCE_KEEP=1") {
			t.Fatalf("err = %v, want one naming the missing owner and the keep flag", err)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("err = %v does not wrap pgx.ErrNoRows", err)
		}
		pcAssertOrder(t, q.sqls, "database_marker", "FROM runs", "FROM users")
	})
	t.Run("ok", func(t *testing.T) {
		owner := uuid.New()
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{
			pcScanInt(1), pcScanInt(120000), func(dest ...any) error { *(dest[0].(*uuid.UUID)) = owner; return nil },
		}}
		runs, got, err := pcPreflightCheck(ctx, q)
		if err != nil || runs != 120000 || got != owner {
			t.Fatalf("got (%d, %v, %v), want (120000, %v, nil)", runs, got, err, owner)
		}
		pcAssertOrder(t, q.sqls, "database_marker", "FROM runs", "FROM users")
	})
	t.Run("marker absent stops before the seed", func(t *testing.T) {
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{pcScanInt(0)}}
		if _, _, err := pcPreflightCheck(ctx, q); err == nil || !strings.Contains(err.Error(), "recovery-reset-v1") {
			t.Fatalf("err = %v, want the marker refusal", err)
		}
		pcAssertOrder(t, q.sqls, "database_marker")
	})
	t.Run("seed too small stops before the owner", func(t *testing.T) {
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{pcScanInt(1), pcScanInt(5)}}
		if _, _, err := pcPreflightCheck(ctx, q); err == nil || !strings.Contains(err.Error(), "seed is absent") {
			t.Fatalf("err = %v, want the seed refusal", err)
		}
		pcAssertOrder(t, q.sqls, "database_marker", "FROM runs")
	})
}

// pcScanTwoInts scripts the run-marker query's (rows, matching) result.
func pcScanTwoInts(rows, matching int) func(dest ...any) error {
	return func(dest ...any) error {
		a, aok := dest[0].(*int)
		b, bok := dest[1].(*int)
		if !aok || !bok {
			return errors.New("unexpected scan targets")
		}
		*a, *b = rows, matching
		return nil
	}
}

// pcAssertRunMarkerArg requires the run-marker query (the one reading uzi_test_harness.run_marker) to
// have run exactly once and to bind exactly one argument, equal to the environment value.
func pcAssertRunMarkerArg(t *testing.T, q *pcFakeQuerier, marker string) {
	t.Helper()
	found := 0
	for i, sql := range q.sqls {
		if !strings.Contains(sql, "uzi_test_harness.run_marker") {
			continue
		}
		found++
		if len(q.args[i]) != 1 || q.args[i][0] != marker {
			t.Errorf("run-marker query bound %#v, want exactly [%q]", q.args[i], marker)
		}
	}
	if found != 1 {
		t.Errorf("%d run-marker queries ran, want 1", found)
	}
}

// TestPcPreflightRunMarker: with UZI_EVIDENCE_RUN_MARKER set, the run-unique marker is checked right
// after the fixed one and before the seed and owner reads; every refusal stops the preflight there.
func TestPcPreflightRunMarker(t *testing.T) {
	ctx := context.Background()
	const marker = "cdr-4894-unit"
	owner := uuid.New()
	t.Run("ok, and it precedes the seed and owner reads", func(t *testing.T) {
		t.Setenv(pcRunMarkerEnv, marker)
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{
			pcScanInt(1), pcScanTwoInts(1, 1), pcScanInt(120000), func(dest ...any) error { *(dest[0].(*uuid.UUID)) = owner; return nil },
		}}
		runs, got, err := pcPreflightCheck(ctx, q)
		if err != nil || runs != 120000 || got != owner {
			t.Fatalf("got (%d, %v, %v), want (120000, %v, nil)", runs, got, err, owner)
		}
		pcAssertOrder(t, q.sqls, "database_marker", "uzi_test_harness.run_marker", "FROM runs", "FROM users")
		pcAssertRunMarkerArg(t, q, marker)
	})
	for _, c := range []struct {
		name   string
		script func(dest ...any) error
	}{
		{"table missing", func(...any) error { return errors.New(`relation "uzi_test_harness.run_marker" does not exist`) }},
		{"no row", pcScanTwoInts(0, 0)},
		{"a different value", pcScanTwoInts(1, 0)},
		{"two rows, one of them equal", pcScanTwoInts(2, 1)},
		{"two rows, neither equal", pcScanTwoInts(2, 0)},
	} {
		t.Run("refuses: "+c.name, func(t *testing.T) {
			t.Setenv(pcRunMarkerEnv, marker)
			q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{pcScanInt(1), c.script}}
			_, _, err := pcPreflightCheck(ctx, q)
			if err == nil || !strings.Contains(err.Error(), "run_marker") || !strings.Contains(err.Error(), "refusing to run") {
				t.Fatalf("err = %v, want a refusal naming run_marker", err)
			}
			// Nothing after the run marker ran: no seed count, no owner lookup.
			pcAssertOrder(t, q.sqls, "database_marker", "uzi_test_harness.run_marker")
			pcAssertRunMarkerArg(t, q, marker)
		})
	}
	t.Run("the fixed marker still comes first", func(t *testing.T) {
		t.Setenv(pcRunMarkerEnv, marker)
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{pcScanInt(0)}}
		if _, _, err := pcPreflightCheck(ctx, q); err == nil || !strings.Contains(err.Error(), "recovery-reset-v1") {
			t.Fatalf("err = %v, want the fixed-marker refusal", err)
		}
		pcAssertOrder(t, q.sqls, "database_marker")
	})
	t.Run("unset reads no run marker", func(t *testing.T) {
		t.Setenv(pcRunMarkerEnv, "")
		q := &pcFakeQuerier{t: t, script: []func(dest ...any) error{
			pcScanInt(1), pcScanInt(120000), func(dest ...any) error { *(dest[0].(*uuid.UUID)) = owner; return nil },
		}}
		if _, _, err := pcPreflightCheck(ctx, q); err != nil {
			t.Fatal(err)
		}
		pcAssertOrder(t, q.sqls, "database_marker", "FROM runs", "FROM users")
	})
}

func TestPcPreflightRunsBeforeMigrations(t *testing.T) {
	fd := pcFindFunc(t, pcParse(t, pcEvidenceFile), pcMainTest)
	var pre, mig token.Pos
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if pcIsCallTo(n, "pcPreflight") && pre == token.NoPos {
			pre = n.Pos()
		}
		if pcIsCallTo(n, "cliLiveDB") && mig == token.NoPos {
			mig = n.Pos()
		}
		return true
	})
	if pre == token.NoPos || mig == token.NoPos {
		t.Fatalf("pcPreflight call found=%v, cliLiveDB call found=%v; both must be in %s", pre != token.NoPos, mig != token.NoPos, pcMainTest)
	}
	if pre >= mig {
		t.Error("pcPreflight must run before cliLiveDB, which applies migrations to the database")
	}
}

// pcNonTestStringLits reports each string literal outside the bodies of the Test* functions named in
// exempt. The opt-in harness test is never exempt: the removed cluster-wide lookup lived in its body.
func pcNonTestStringLits(f *ast.File, contains string, exempt func(name string) bool) []string {
	var hits []string
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && exempt(fd.Name.Name) {
			continue
		}
		ast.Inspect(d, func(n ast.Node) bool {
			if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING && strings.Contains(bl.Value, contains) {
				hits = append(hits, bl.Value)
			}
			return true
		})
	}
	return hits
}

func TestPcBuildOnceReadsSessionPIDFirst(t *testing.T) {
	f := pcParse(t, pcEvidenceFile)
	fd := pcFindFunc(t, f, "pcBuildOnce")
	var cb *ast.FuncLit
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RunBuild" && len(c.Args) > 0 {
				if fl, ok := c.Args[len(c.Args)-1].(*ast.FuncLit); ok {
					cb = fl
				}
			}
		}
		return true
	})
	if cb == nil || len(cb.Body.List) == 0 {
		t.Fatal("no RunBuild callback in pcBuildOnce")
	}
	first, ok := cb.Body.List[0].(*ast.AssignStmt)
	if !ok || len(first.Rhs) != 1 || !pcIsCallTo(first.Rhs[0], "sessionPID") {
		t.Error("the RunBuild callback's first statement must assign the result of the sessionPID call, before anything else touches the snapshot")
	}
	resolved := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "sessionPID" {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "d" {
				resolved = true
			}
		}
		return true
	})
	if !resolved {
		t.Error("pcBuildOnce must resolve the pid lookup from d.sessionPID")
	}
	// The evidence file exempts nothing (its only Test* is the harness itself); the unit file exempts
	// its own tests, one of which reads pg_locks as the oracle.
	exempt := map[string]func(string) bool{
		pcEvidenceFile: func(string) bool { return false },
		pcUnitFile:     func(n string) bool { return strings.HasPrefix(n, "Test") },
	}
	for _, name := range []string{pcEvidenceFile, pcUnitFile} {
		if hits := pcNonTestStringLits(pcParse(t, name), "pg_locks", exempt[name]); len(hits) != 0 {
			t.Errorf("%s: the harness or a helper reads pg_locks (%d literals): the build pid must come from the snapshot's own backend", name, len(hits))
		}
	}
}

// Live tests. Each resets the stored set and the failure state, as the scheduler LiveDB tests do.

var errPIDLookup = errors.New("injected pid lookup failure")

func pcLiveFixture(t *testing.T) *anFixture {
	t.Helper()
	f := newAnFixture(t, apYear)
	apSchedResetState(t, f.pool)
	t.Cleanup(func() { apSchedResetState(t, f.pool) })
	return f
}

func pcStoredDocs(t *testing.T, f *anFixture) []store.ListAnalyticsPrecomputedDocsRow {
	t.Helper()
	rows, err := store.New(f.pool).ListAnalyticsPrecomputedDocs(context.Background(), AllTimeSpendSection)
	if err != nil {
		t.Fatalf("list stored docs: %v", err)
	}
	return rows
}

type pcPublishCount struct{ n int }

func (c *pcPublishCount) publish(ctx context.Context, s *store.AnalyticsPrecomputeSession, section string, counter int64, at time.Time, docs []store.AnalyticsPrecomputedDoc) error {
	c.n++
	return s.Publish(ctx, section, counter, at, docs)
}

func TestPcBuildOncePIDFailureLiveDB(t *testing.T) {
	f := pcLiveFixture(t)
	ctx := context.Background()
	now := f.now

	// run builds with d, then checks the build failed, published nothing and left the stored set as it was.
	run := func(t *testing.T, d pcBuildDeps) pcBuildResult {
		t.Helper()
		before := pcStoredDocs(t, f)
		var pubs pcPublishCount
		d.publish = pubs.publish
		onPID := 0
		d.onPID = func(int64) { onPID++ }
		res := pcBuildOnce(ctx, f.pool, now, d)
		if res.err == nil {
			t.Fatal("build succeeded, want the pid lookup failure to fail it")
		}
		if res.pid != 0 || onPID != 0 {
			t.Errorf("pid = %d, onPID calls = %d, want neither set after a failed lookup", res.pid, onPID)
		}
		if pubs.n != 0 {
			t.Errorf("publish ran %d times after a failed pid lookup, want 0", pubs.n)
		}
		if after := pcStoredDocs(t, f); !reflect.DeepEqual(before, after) {
			t.Errorf("stored set changed: %d rows before, %d after", len(before), len(after))
		}
		return res
	}

	t.Run("injected lookup error", func(t *testing.T) {
		res := run(t, pcBuildDeps{sessionPID: func(context.Context, *store.AnalyticsSnapshot) (int64, error) {
			return 0, errPIDLookup
		}})
		if !errors.Is(res.err, errPIDLookup) {
			t.Errorf("err = %v, want it to wrap errPIDLookup", res.err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		res := run(t, pcBuildDeps{sessionPID: func(c context.Context, snap *store.AnalyticsSnapshot) (int64, error) {
			cc, cancel := context.WithCancel(c)
			cancel()
			return pcSessionPID(cc, snap)
		}})
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", res.err)
		}
	})

	// A statement that fails with an ordinary error inside the savepoint comes back as gaugeErr
	// with a nil err. A decoy pg_backend_pid in a schema ahead of pg_catalog makes the lookup fail
	// that way. Mutation caught: a pcSessionPID that drops gaugeErr (the build would then fail only
	// on the generic pid 0 refusal, with no PgError in the chain).
	t.Run("statement failure inside the savepoint", func(t *testing.T) {
		schema := "pcdecoy_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		cliMustExec(t, f.pool, `CREATE SCHEMA `+schema)
		t.Cleanup(func() { cliMustExec(t, f.pool, `DROP SCHEMA `+schema+` CASCADE`) })
		cliMustExec(t, f.pool, `CREATE FUNCTION `+schema+`.pg_backend_pid() RETURNS integer LANGUAGE plpgsql
		    AS $$ BEGIN RAISE EXCEPTION 'pcdecoy' USING ERRCODE = '22012'; END $$`)
		res := run(t, pcBuildDeps{sessionPID: func(c context.Context, snap *store.AnalyticsSnapshot) (int64, error) {
			gaugeErr, err := snap.Savepoint(c, func(c context.Context, _ *store.Queries, db store.DBTX) error {
				_, e := db.Exec(c, "SET LOCAL search_path = "+schema+", pg_catalog")
				return e
			})
			if err = errors.Join(gaugeErr, err); err != nil {
				return 0, err
			}
			return pcSessionPID(c, snap)
		}})
		var pgErr *pgconn.PgError
		if !errors.As(res.err, &pgErr) || pgErr.Code != "22012" {
			t.Errorf("err = %v, want the statement's PgError 22012 carried through pcSessionPID", res.err)
		}
	})
}

func TestPcBuildOncePublishesWithSessionPIDLiveDB(t *testing.T) {
	f := pcLiveFixture(t)
	var holder int64
	var holderErr error
	var gotPID []int64
	res := pcBuildOnce(context.Background(), f.pool, f.now, pcBuildDeps{
		onPID: func(p int64) { gotPID = append(gotPID, p) },
		before: func(i int, _ string) {
			if i != 1 {
				return
			}
			// The two-int session lock (class, 0) is advisory objsubid 2.
			holderErr = f.pool.QueryRow(context.Background(),
				`SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted AND classid::bigint = $1 AND objid = 0 AND objsubid = 2 LIMIT 1`,
				int64(store.AnalyticsPrecomputeLockClass)).Scan(&holder)
		},
	})
	if res.err != nil {
		t.Fatalf("build: %v", res.err)
	}
	if holderErr != nil {
		t.Fatalf("lock holder lookup: %v", holderErr)
	}
	if res.pid == 0 || res.pid != holder {
		t.Errorf("pid = %d, lock holder = %d, want the same nonzero backend", res.pid, holder)
	}
	if len(gotPID) != 1 || gotPID[0] != res.pid {
		t.Errorf("onPID calls = %v, want exactly one with %d", gotPID, res.pid)
	}
	// publish is left at its default (the session's own Publish): verify what was really stored.
	stored := pcStoredDocs(t, f)
	if len(stored) != len(AllTimeSpendKeys()) || len(res.docs) != len(stored) {
		t.Fatalf("stored docs = %d, built docs = %d, want %d of each", len(stored), len(res.docs), len(AllTimeSpendKeys()))
	}
	built := map[string][]byte{}
	for _, d := range res.docs {
		built[d.Key] = d.Document
	}
	for _, row := range stored {
		doc, ok := built[row.VariantKey]
		if !ok {
			t.Errorf("stored key %q was not built", row.VariantKey)
			continue
		}
		if !bytes.Equal(row.Document, doc) {
			t.Errorf("stored body for %q differs from the built one:\n got %s\nwant %s", row.VariantKey, row.Document, doc)
		}
		if !row.GeneratedAt.Valid || !row.GeneratedAt.Time.Equal(f.now) {
			t.Errorf("stored generated_at for %q = %v, want %s", row.VariantKey, row.GeneratedAt, f.now)
		}
	}
}

// pcSessionPID must name the backend the snapshot runs on. A decoy session holds the same advisory
// lock class, so a cluster-wide pg_locks lookup would return the decoy, and a pid read on another
// pooled connection would return a third backend; only the snapshot's own backend matches.
func TestPcSessionPIDIsTheSnapshotBackendLiveDB(t *testing.T) {
	f := pcLiveFixture(t)
	ctx := context.Background()

	dl, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire decoy: %v", err)
	}
	decoy := dl.Hijack()
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Unlock first: Close releases the session lock only once the backend exits, which a
		// following test taking the same lock could race.
		var unlocked bool
		_ = decoy.QueryRow(cctx, `SELECT pg_advisory_unlock($1, 0)`, store.AnalyticsPrecomputeLockClass).Scan(&unlocked)
		_ = decoy.Close(cctx)
	})
	lctx, lcancel := context.WithTimeout(ctx, 5*time.Second)
	defer lcancel()
	var locked bool
	if err := decoy.QueryRow(lctx, `SELECT pg_advisory_lock($1, 0) IS NOT NULL`, store.AnalyticsPrecomputeLockClass).Scan(&locked); err != nil {
		t.Fatalf("decoy lock: %v", err)
	}
	decoyPID := int64(decoy.PgConn().PID())

	lease, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	want := int64(lease.Conn().PgConn().PID())
	var got int64
	rerr := store.RunAnalyticsSnapshot(ctx, lease, func(c context.Context, snap *store.AnalyticsSnapshot) error {
		var perr error
		got, perr = pcSessionPID(c, snap)
		return perr
	})
	lease.Release()
	if rerr != nil {
		t.Fatalf("snapshot: %v", rerr)
	}
	if want == decoyPID {
		t.Fatalf("decoy and snapshot share backend %d", want)
	}
	if got != want {
		t.Errorf("pcSessionPID = %d, want the snapshot backend %d (decoy lock holder is %d)", got, want, decoyPID)
	}
}
