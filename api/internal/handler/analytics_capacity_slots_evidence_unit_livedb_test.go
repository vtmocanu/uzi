//go:build analyticsevidence

package handler

import (
	"go/ast"
	"go/token"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Focused tests of the Capacity slots evidence harness's own wiring and helpers (issue #4893 m3).
// None needs a database or an env gate.

const (
	slotsEvLiveFile   = "analytics_capacity_slots_evidence_livedb_test.go"
	slotsEvStoredFile = "analytics_capacity_slots_storedpass_evidence_livedb_test.go"
	slotsEvLiveTest   = "TestAnalyticsCapacitySlotsEvidenceLiveDB"
	slotsEvStoredTest = "TestAnalyticsCapacitySlotsStoredPassEvidenceLiveDB"
)

// slotsEvWriters are the calls that migrate, seed, delete, publish or insert. Each harness test
// must reach pcPreflight, the check of the throwaway marker row, the seed and its owner, before any
// of them.
var (
	slotsEvWriterFuncs   = []string{"cliLiveDB", "cliMustExec", "cliSeedUser", "slotsEvEnsureSeed", "slotsEvSeed"}
	slotsEvWriterMethods = []string{"Exec", "Migrate", "Pass", "Start", "CopyFrom", "SendBatch"}
)

func slotsEvIsWriter(n ast.Node) (string, bool) {
	c, ok := n.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	switch fn := c.Fun.(type) {
	case *ast.Ident:
		for _, name := range slotsEvWriterFuncs {
			if fn.Name == name {
				return name, true
			}
		}
	case *ast.SelectorExpr:
		for _, name := range slotsEvWriterMethods {
			if fn.Sel.Name == name {
				return name, true
			}
		}
	}
	return "", false
}

func TestSlotsEvPreflightRunsBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct{ file, test string }{
		{slotsEvLiveFile, slotsEvLiveTest},
		{slotsEvStoredFile, slotsEvStoredTest},
	} {
		t.Run(tc.test, func(t *testing.T) {
			fd := pcFindFunc(t, pcParse(t, tc.file), tc.test)
			var pre, skip, firstWrite token.Pos
			var firstWriteName string
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if pcIsCallTo(n, "pcPreflight") && pre == token.NoPos {
					pre = n.Pos()
				}
				if c, ok := n.(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Skip" && skip == token.NoPos {
						skip = n.Pos()
					}
				}
				if name, ok := slotsEvIsWriter(n); ok && (firstWrite == token.NoPos || n.Pos() < firstWrite) {
					firstWrite, firstWriteName = n.Pos(), name
				}
				return true
			})
			if pre == token.NoPos {
				t.Fatalf("no pcPreflight call in %s", tc.test)
			}
			if firstWrite == token.NoPos {
				t.Fatalf("no migrating or writing call found in %s; the list of writers is stale", tc.test)
			}
			if pre >= firstWrite {
				t.Errorf("pcPreflight must run before %s, which migrates or writes", firstWriteName)
			}
			if skip == token.NoPos || skip >= pre {
				t.Errorf("the env gate (t.Skip) must run before pcPreflight (skip found=%v)", skip != token.NoPos)
			}
		})
	}
}

// slotsEvTopLevelNames collects the names declared at the top level of f.
func slotsEvTopLevelNames(f *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				names[d.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					names[s.Name.Name] = true
				case *ast.ValueSpec:
					for _, id := range s.Names {
						names[id.Name] = true
					}
				}
			}
		}
	}
	return names
}

// The stored pass test is copied into an export of the base revision, which has none of the live
// harness file: it must not name anything the live file declares.
func TestSlotsEvStoredPassIsSelfContained(t *testing.T) {
	live := slotsEvTopLevelNames(pcParse(t, slotsEvLiveFile))
	delete(live, "_")
	stored := pcParse(t, slotsEvStoredFile)
	ast.Inspect(stored, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && live[id.Name] && id.Obj == nil {
			t.Errorf("%s uses %s, which only the live harness file declares", slotsEvStoredFile, id.Name)
		}
		return true
	})
	for name := range slotsEvTopLevelNames(stored) {
		if live[name] {
			t.Errorf("%s and %s both declare %s", slotsEvStoredFile, slotsEvLiveFile, name)
		}
	}
}

// The base-copy edit is exactly one line: the AllTimeSections call, alone on its line, under its
// comment, and the only such call in the file.
func TestSlotsEvStoredPassBaseCopyEditIsOneLine(t *testing.T) {
	src, err := os.ReadFile(slotsEvStoredFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	calls := 0
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "//") || !strings.Contains(trimmed, "AllTimeSections(") {
			continue
		}
		calls++
		if trimmed != "sections := AllTimeSections(0)" {
			t.Errorf("line %d: %q, want the call alone on its line", i+1, trimmed)
		}
		if i == 0 || strings.TrimSpace(lines[i-1]) != "// base revision: AllTimeSections()" {
			t.Errorf("line %d: the call must follow the comment %q", i+1, "// base revision: AllTimeSections()")
		}
	}
	if calls != 1 {
		t.Errorf("%d AllTimeSections calls, want 1", calls)
	}
}

func TestSlotsEvCheckResponse(t *testing.T) {
	good := `{"from":"2026-11-14T00:00:00Z","slots":{"history_start":null,"outside_calendar_samples":0,"buckets":[{"sampled_slots":0,"samples":0},{"sampled_slots":3,"samples":9}]}}`
	r, samples, err := slotsEvCheckResponse(http.StatusOK, []byte(good))
	if err != nil {
		t.Fatalf("good response: %v", err)
	}
	if samples != 9 || r.Slots == nil || len(r.Slots.Buckets) != 2 || !r.From.Equal(time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("decoded %+v samples %d", r, samples)
	}
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"503":                {http.StatusServiceUnavailable, `{"error":"analytics read timed out"}`},
		"slots null":         {http.StatusOK, `{"from":"2026-11-14T00:00:00Z","slots":null}`},
		"slots absent":       {http.StatusOK, `{"from":"2026-11-14T00:00:00Z"}`},
		"no buckets":         {http.StatusOK, `{"slots":{"buckets":[]}}`},
		"no sampled bucket":  {http.StatusOK, `{"slots":{"buckets":[{"sampled_slots":0,"samples":0}]}}`},
		"not json":           {http.StatusOK, `<html>`},
		"misnamed sampled":   {http.StatusOK, `{"slots":{"buckets":[{"sampledSlots":4}]}}`},
		"404":                {http.StatusNotFound, ``},
		"slots non-object":   {http.StatusOK, `{"slots":3}`},
		"buckets not a list": {http.StatusOK, `{"slots":{"buckets":{"sampled_slots":4}}}`},
	} {
		if _, _, err := slotsEvCheckResponse(tc.status, []byte(tc.body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSlotsEvParsePlan(t *testing.T) {
	raw := `[{"Plan":{"Node Type":"Sort","Plans":[
	  {"Node Type":"Gather","Workers Planned":2,"Workers Launched":2,"Plans":[
	    {"Node Type":"Parallel Index Only Scan","Index Name":"worker_capacity_samples_bucket_start_idx"}]},
	  {"Node Type":"Limit","Parent Relationship":"InitPlan","Plans":[
	    {"Node Type":"Index Only Scan","Index Name":"worker_capacity_samples_bucket_start_idx"}]},
	  {"Node Type":"Gather","Workers Planned":2,"Workers Launched":1,"Plans":[
	    {"Node Type":"Index Scan","Index Name":"worker_capacity_samples_user_idx"}]}]},
	  "Planning Time":0.4,"Execution Time":1234.5}]`
	info, err := slotsEvParsePlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	if info.workersPlanned != 4 || info.workersLaunched != 3 || info.execMS != 1234.5 {
		t.Errorf("info = %+v", info)
	}
	if got := strings.Join(info.indexes, ","); got != "worker_capacity_samples_bucket_start_idx,worker_capacity_samples_user_idx" {
		t.Errorf("indexes = %s", got)
	}
	for _, bad := range []string{``, `[]`, `{}`, `[{"Execution Time":1}]`, `not json`} {
		if _, err := slotsEvParsePlan(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// A plan that launched no workers reads as zero, not as an error.
	if info, err := slotsEvParsePlan(`[{"Plan":{"Node Type":"Seq Scan"},"Execution Time":2}]`); err != nil || info.workersLaunched != 0 {
		t.Errorf("serial plan: %+v, %v", info, err)
	}
}

func TestSlotsEvSeedShape(t *testing.T) {
	for _, tc := range []struct {
		scale     float64
		fleet, up int
	}{{1, 90, 365}, {0.05, 5, 18}, {0.001, 1, 1}, {2, 180, 730}} {
		if got := slotsEvDays(slotsEvFleetDays, tc.scale); got != tc.fleet {
			t.Errorf("scale %g: fleet days %d, want %d", tc.scale, got, tc.fleet)
		}
		if got := slotsEvDays(slotsEvTopDays, tc.scale); got != tc.up {
			t.Errorf("scale %g: top days %d, want %d", tc.scale, got, tc.up)
		}
	}
	// The full-size seed is the PRD's: 500 fleet workers x 90 days plus 10 x 365 days.
	fleet := int64(slotsEvFleetOwners*slotsEvWorkersPerOwner) * slotsEvFleetDays * slotsEvGridPerDay
	top := int64(slotsEvWorkersPerOwner) * slotsEvTopDays * slotsEvGridPerDay
	if fleet != 12_960_000 || top != 1_051_200 {
		t.Errorf("fleet %d top %d rows, want 12960000 and 1051200", fleet, top)
	}
	now, err := time.Parse(time.RFC3339, pcNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	if !slotsEvOnGrid(now) || slotsEvOnGrid(now.Add(time.Second)) {
		t.Error("slotsEvOnGrid wrong for the pinned clock")
	}
}

func TestSlotsEvSmokeReasonsAndVerdict(t *testing.T) {
	// Derived from the seed's shape, apart from the literal 14,011,200 the PRD fixes.
	fleet := int64(slotsEvFleetOwners*slotsEvWorkersPerOwner) * slotsEvFleetDays * slotsEvGridPerDay
	top := int64(slotsEvWorkersPerOwner) * slotsEvTopDays * slotsEvGridPerDay
	if full := int64(slotsEvFullRows); full != fleet+top || full != 14_011_200 {
		t.Fatalf("slotsEvFullRows = %d, the seed shape gives %d", full, fleet+top)
	}
	if got := slotsEvSmokeReasons(1, 20, slotsEvFullRows); len(got) != 0 {
		t.Errorf("a full run has reasons %v", got)
	}
	if got := slotsEvSmokeReasons(1, 500, slotsEvFullRows); len(got) != 0 {
		t.Errorf("more runs than the minimum has reasons %v", got)
	}
	for name, tc := range map[string]struct {
		scale float64
		runs  int
		rows  int64
		want  int
	}{
		"scale":                {0.05, 20, slotsEvFullRows, 1},
		"runs":                 {1, 19, slotsEvFullRows, 1},
		"reused small table":   {1, 20, 771840, 1},
		"reused empty table":   {1, 20, 0, 1},
		"one row short":        {1, 20, slotsEvFullRows - 1, 1},
		"one row over":         {1, 20, slotsEvFullRows + 1, 1},
		"scale, runs and rows": {0.05, 3, 771840, 3},
	} {
		if got := slotsEvSmokeReasons(tc.scale, tc.runs, tc.rows); len(got) != tc.want {
			t.Errorf("%s: %d reasons %v, want %d", name, len(got), got, tc.want)
		}
	}
	for _, tc := range []struct {
		p95   time.Duration
		smoke bool
		want  string
	}{
		{time.Second, false, "PASS"},
		{slotsEvP95Limit, false, "PASS"},
		{slotsEvP95Limit + time.Nanosecond, false, "MISS"},
		{time.Millisecond, true, "SMOKE"},
		{time.Minute, true, "SMOKE"},
	} {
		if got := slotsEvVerdict(tc.p95, tc.smoke); got != tc.want {
			t.Errorf("verdict(%s, smoke=%v) = %s, want %s", tc.p95, tc.smoke, got, tc.want)
		}
	}
}

func TestSlotsEvStoredRowCheckAndVerdict(t *testing.T) {
	if slotsStoredFullRows != slotsEvFullRows {
		t.Fatalf("the stored file's seed size %d differs from the live harness's %d", slotsStoredFullRows, slotsEvFullRows)
	}
	if smoke, err := slotsStoredCheckRows(slotsStoredFullRows, false); smoke || err != nil {
		t.Errorf("full table: smoke=%v err=%v", smoke, err)
	}
	if smoke, err := slotsStoredCheckRows(slotsStoredFullRows, true); smoke || err != nil {
		t.Errorf("full table with the smoke escape: smoke=%v err=%v", smoke, err)
	}
	for _, rows := range []int64{0, 771840, slotsStoredFullRows - 1, slotsStoredFullRows + 1} {
		if smoke, err := slotsStoredCheckRows(rows, false); err == nil || smoke {
			t.Errorf("%d rows without the escape: smoke=%v err=%v, want an error", rows, smoke, err)
		}
		if smoke, err := slotsStoredCheckRows(rows, true); err != nil || !smoke {
			t.Errorf("%d rows with the escape: smoke=%v err=%v, want smoke", rows, smoke, err)
		}
	}
	for _, tc := range []struct {
		elapsed time.Duration
		smoke   bool
		want    string
	}{
		{time.Minute, false, "PASS"},
		{slotsStoredBound, false, "PASS"},
		{slotsStoredBound + time.Nanosecond, false, "MISS"},
		{time.Second, true, "SMOKE"},
		{time.Hour, true, "SMOKE"},
	} {
		if got := slotsStoredVerdict(tc.elapsed, tc.smoke); got != tc.want {
			t.Errorf("verdict(%s, smoke=%v) = %s, want %s", tc.elapsed, tc.smoke, got, tc.want)
		}
	}
}
