package store_test

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// proTestDoc wraps one node as an EXPLAIN (ANALYZE, FORMAT JSON) result.
func proTestDoc(node string) []byte { return []byte(`[{"Plan": ` + node + `}]`) }

func TestPRORowsBudget(t *testing.T) {
	node := func(rows string, loops int, extra string) *proPlanNode {
		n := `{"Node Type": "Index Scan", "Relation Name": "runs", "Actual Rows": ` + rows + `, "Actual Loops": ` + strconv.Itoa(loops) + extra + `}`
		return proParse(t, "fixture", proTestDoc(n))
	}
	for _, c := range []struct {
		name        string
		n           *proPlanNode
		budget      int64
		wantVerdict string
		wantLo      int64
		wantHi      int64
		wantMulti   bool
	}{
		{"single loop within", node("5", 1, `, "Rows Removed by Filter": 2`), 7, "within", 7, 7, false},
		{"single loop over", node("5", 1, `, "Rows Removed by Filter": 2`), 6, "over", 7, 7, false},
		{"single loop recheck counts", node("5", 1, `, "Rows Removed by Index Recheck": 3`), 7, "over", 8, 8, false},
		{"two loops, no removed keys, exact", node("5.00", 2, ``), 10, "within", 10, 10, true},
		{"two loops, no removed keys, over", node("5.00", 2, ``), 9, "over", 10, 10, true},
		{"three loops, removed key omitted", node("1.00", 3, ``), 3, "within", 3, 3, true},
		{"three loops, removed reported as 0 widens hi", node("1.00", 3, `, "Rows Removed by Filter": 0`), 3, "inconclusive", 3, 4, true},
		{"straddle", node("1.33", 3, `, "Rows Removed by Filter": 1`), 7, "inconclusive", 6, 8, true},
		{"clearly within", node("1.33", 3, `, "Rows Removed by Filter": 1`), 100, "within", 6, 8, true},
		{"clearly over", node("1.33", 3, `, "Rows Removed by Filter": 1`), 5, "over", 6, 8, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			nodes := []*proPlanNode{c.n}
			v, lo, hi := proRowsBudget(nodes, c.budget)
			if v != c.wantVerdict || lo != c.wantLo || hi != c.wantHi {
				t.Errorf("proRowsBudget = %s [%d,%d], want %s [%d,%d]", v, lo, hi, c.wantVerdict, c.wantLo, c.wantHi)
			}
			if _, _, multi := proRowsRange(nodes); multi != c.wantMulti {
				t.Errorf("multiLoop = %v, want %v", multi, c.wantMulti)
			}
		})
	}
}

func TestPROPlanNodeDecodeKeepsFloats(t *testing.T) {
	const raw = `{"Node Type": "Nested Loop", "Actual Rows": 3, "Actual Loops": 1, "Plans": [
	  {"Node Type": "Index Scan", "Relation Name": "runs", "Index Name": "idx_runs_user", "Actual Rows": 1.33, "Actual Loops": 3,
	   "Rows Removed by Filter": 1, "Rows Removed by Index Recheck": 2, "Plans": [
	     {"Node Type": "Bitmap Index Scan", "Actual Rows": 0.5, "Actual Loops": 4}]},
	  {"Node Type": "CTE Scan", "CTE Name": "sr", "Subplan Name": "CTE sr", "Parent Relationship": "InitPlan", "Actual Rows": 7, "Actual Loops": 2}]}`
	type plain struct {
		NodeType             string  `json:"Node Type"`
		RelationName         string  `json:"Relation Name"`
		IndexName            string  `json:"Index Name"`
		CTEName              string  `json:"CTE Name"`
		SubplanName          string  `json:"Subplan Name"`
		ParentRelationship   string  `json:"Parent Relationship"`
		ActualRows           float64 `json:"Actual Rows"`
		ActualLoops          float64 `json:"Actual Loops"`
		RowsRemovedByFilter  float64 `json:"Rows Removed by Filter"`
		RowsRemovedByRecheck float64 `json:"Rows Removed by Index Recheck"`
		Plans                []plain `json:"Plans"`
	}
	var want plain
	if err := json.Unmarshal([]byte(raw), &want); err != nil {
		t.Fatal(err)
	}
	got := proParse(t, "keeps floats", proTestDoc(raw))
	var cmp func(path string, g *proPlanNode, w *plain)
	cmp = func(path string, g *proPlanNode, w *plain) {
		if g.NodeType != w.NodeType || g.RelationName != w.RelationName || g.IndexName != w.IndexName || g.CTEName != w.CTEName ||
			g.SubplanName != w.SubplanName || g.ParentRelationship != w.ParentRelationship || g.ActualRows != w.ActualRows ||
			g.ActualLoops != w.ActualLoops || g.RowsRemovedByFilter != w.RowsRemovedByFilter || g.RowsRemovedByRecheck != w.RowsRemovedByRecheck {
			t.Errorf("%s: decoded %+v, plain decode %+v", path, *g, *w)
		}
		if len(g.Plans) != len(w.Plans) {
			t.Errorf("%s: %d children, plain decode %d", path, len(g.Plans), len(w.Plans))
			return
		}
		for i := range g.Plans {
			cmp(path+"/"+w.Plans[i].NodeType, &g.Plans[i], &w.Plans[i])
		}
	}
	cmp("root", got, &want)
	child := got.Plans[0]
	if child.rawActualRows == nil || child.rawActualRows.String() != "1.33" ||
		child.rawRemovedByFilter == nil || child.rawRemovedByFilter.String() != "1" ||
		child.rawRemovedByRecheck == nil || child.rawRemovedByRecheck.String() != "2" {
		t.Errorf("raw copies of the child = %v %v %v, want 1.33, 1, 2", child.rawActualRows, child.rawRemovedByFilter, child.rawRemovedByRecheck)
	}
	if grand := child.Plans[0]; grand.rawActualRows == nil || grand.rawRemovedByFilter != nil || grand.rawRemovedByRecheck != nil {
		t.Errorf("nested child raw copies: rows %v removed %v recheck %v, want rows set and removed counters absent", grand.rawActualRows, grand.rawRemovedByFilter, grand.rawRemovedByRecheck)
	}
}

// proFindRelation returns the first node scanning rel.
func proFindRelation(root *proPlanNode, rel string) *proPlanNode {
	nodes := proRelationNodes(root, rel, nil)
	if len(nodes) == 0 {
		return nil
	}
	return nodes[0]
}

// proFindRawNode walks a decoded EXPLAIN document and returns the first object whose Relation Name is rel.
func proFindRawNode(v any, rel string) map[string]any {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if m := proFindRawNode(e, rel); m != nil {
				return m
			}
		}
	case map[string]any:
		if x["Relation Name"] == rel {
			return x
		}
		for _, e := range x {
			if m := proFindRawNode(e, rel); m != nil {
				return m
			}
		}
	}
	return nil
}

// TestPRORowsRangeMatchesPG18LiveDB runs a three-loop nested loop on temp tables and checks that
// the printed multi-loop averages are the rounded ones proRowsRange assumes, and that its range
// contains the true totals.
func TestPRORowsRangeMatchesPG18LiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var major int
	if err := tx.QueryRow(ctx, `SELECT current_setting('server_version_num')::int / 10000`).Scan(&major); err != nil {
		t.Fatal(err)
	}
	if major != 18 {
		t.Fatalf("server major version %d, want 18: the multi-loop EXPLAIN formats proRowsRange relies on were verified on PostgreSQL 18; re-verify them before changing this expectation", major)
	}
	for _, q := range []string{
		`CREATE TEMP TABLE pr_rng_outer (k int) ON COMMIT DROP`,
		`CREATE TEMP TABLE pr_rng_inner (k int, flag boolean) ON COMMIT DROP`,
		`INSERT INTO pr_rng_outer VALUES (1), (2), (3)`,
		// Per outer row: 1, 1, 2 matching rows and 0, 1, 2 rejected by the flag filter.
		`INSERT INTO pr_rng_inner VALUES (1, true), (2, true), (2, false), (3, true), (3, true), (3, false), (3, false)`,
		`CREATE INDEX pr_rng_inner_k ON pr_rng_inner (k)`,
		`ANALYZE pr_rng_outer`,
		`ANALYZE pr_rng_inner`,
		`SET LOCAL enable_hashjoin = off`,
		`SET LOCAL enable_mergejoin = off`,
		`SET LOCAL enable_material = off`,
		`SET LOCAL enable_seqscan = off`,
		`SET LOCAL enable_bitmapscan = off`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	explain := func(query string) (*proPlanNode, []byte) {
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query).Scan(&raw); err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		root := proParse(t, "pg18", raw)
		return root, raw
	}

	// OFFSET 0 keeps the lateral subquery from being pulled up, so the outer table drives three loops.
	filtered, filteredRaw := explain(`SELECT count(*) FROM pr_rng_outer o CROSS JOIN LATERAL
	    (SELECT i.k FROM pr_rng_inner i WHERE i.k = o.k AND i.flag OFFSET 0) s`)
	inner := proFindRelation(filtered, "pr_rng_inner")
	if inner == nil {
		t.Fatalf("no node scans pr_rng_inner:\n%s", proRender(filtered, 0))
	}
	if inner.ActualLoops != 3 {
		t.Fatalf("inner node ran %.0f loops, want 3:\n%s", inner.ActualLoops, proRender(filtered, 0))
	}
	if inner.rawActualRows == nil || inner.rawActualRows.String() != "1.33" {
		t.Errorf("printed Actual Rows = %v, want 1.33 (4 rows over 3 loops)", inner.rawActualRows)
	}
	if inner.rawRemovedByFilter == nil || strings.Contains(inner.rawRemovedByFilter.String(), ".") || inner.rawRemovedByFilter.String() != "1" {
		t.Errorf("printed Rows Removed by Filter = %v, want 1 with no decimal point (3 rows over 3 loops)", inner.rawRemovedByFilter)
	}
	var doc any
	if err := json.Unmarshal(filteredRaw, &doc); err != nil {
		t.Fatal(err)
	}
	rawInner := proFindRawNode(doc, "pr_rng_inner")
	if rawInner == nil {
		t.Fatal("raw inner node not found")
	}
	for k := range rawInner {
		if strings.Contains(k, "Total Rows") {
			t.Errorf("the inner node has a %q key; PostgreSQL exposes no exact multi-loop total, re-derive proRowsRange", k)
		}
	}
	lo, hi, multi := proRowsRange([]*proPlanNode{inner})
	if !multi || lo > 7 || hi < 7 {
		t.Errorf("range [%d,%d] multi=%v does not contain the true 4 returned + 3 removed = 7 rows:\n%s", lo, hi, multi, proRender(filtered, 0))
	}

	// Without the filter qual no filter counter is printed at all (nil copy = absent = exactly 0).
	plain, _ := explain(`SELECT count(*) FROM pr_rng_outer o CROSS JOIN LATERAL
	    (SELECT i.k FROM pr_rng_inner i WHERE i.k = o.k OFFSET 0) s`)
	pInner := proFindRelation(plain, "pr_rng_inner")
	if pInner == nil || pInner.ActualLoops != 3 {
		t.Fatalf("unfiltered inner node missing or not 3 loops:\n%s", proRender(plain, 0))
	}
	if pInner.rawRemovedByFilter != nil {
		t.Errorf("unfiltered inner node printed Rows Removed by Filter = %v, want the key absent", pInner.rawRemovedByFilter)
	}
	if lo, hi, _ := proRowsRange([]*proPlanNode{pInner}); lo > 7 || hi < 7 {
		t.Errorf("unfiltered range [%d,%d] does not contain the true 7 rows:\n%s", lo, hi, proRender(plain, 0))
	}
}
