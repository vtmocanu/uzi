//go:build analyticsevidence

package store_test

import "testing"

// Controls for the Flow plan guard flInputScanProblems (analytics_flow_evidence_livedb_test.go).
// They need no database: the plans are synthetic maps shaped like decoded EXPLAIN (FORMAT JSON).

type gNode = map[string]any

func gPlans(kids ...gNode) []any {
	out := make([]any, len(kids))
	for i, k := range kids {
		out[i] = k
	}
	return out
}

func gBitmapLeaf(index, cond, rel string) gNode {
	return gNode{"Node Type": "Bitmap Index Scan", "Index Name": index, "Index Cond": cond, "Parent Relationship": rel}
}

func gHeap(kids ...gNode) gNode {
	return gNode{"Node Type": "Bitmap Heap Scan", "Relation Name": "run_user_inputs", "Parent Relationship": "Inner", "Plans": gPlans(kids...)}
}

func gIndexScan(cond string) gNode {
	return gNode{"Node Type": "Index Scan", "Relation Name": "run_user_inputs", "Index Name": flInputIndex, "Index Cond": cond, "Parent Relationship": "Inner"}
}

func gUnder(child gNode) gNode {
	return gNode{"Node Type": "Nested Loop", "Plans": gPlans(
		gNode{"Node Type": "Seq Scan", "Relation Name": "runs", "Parent Relationship": "Outer"}, child)}
}

func gBitmapSet(nodeType string, members ...gNode) gNode {
	return gNode{"Node Type": nodeType, "Parent Relationship": "Outer", "Plans": gPlans(members...)}
}

func TestFlowInputScanGuardControls(t *testing.T) {
	const kindIdx = "idx_run_user_inputs_kind"
	valid := func(rel string) gNode { return gBitmapLeaf(flInputIndex, "(run_id = r.id)", rel) }
	kindLeaf := func(rel string) gNode { return gBitmapLeaf(kindIdx, "(kind = 'approve_plan'::text)", rel) }

	cases := []struct {
		name string
		plan gNode
		ok   bool
	}{
		{"pos/bitmap-heap-single-leaf", gUnder(gHeap(valid("Outer"))), true},
		{"pos/index-scan-run_id-any", gUnder(gIndexScan("(run_user_inputs.run_id = ANY ('{a,b}'::uuid[]))")), true},
		{"pos/bitmapor-two-valid-leaves", gUnder(gHeap(gBitmapSet("BitmapOr", valid("Member"), valid("Member")))), true},
		{"pos/valid-leaf-plus-initplan-child", gUnder(gHeap(valid("Outer"),
			gNode{"Node Type": "Result", "Parent Relationship": "InitPlan"})), true},
		// An InitPlan child of a BitmapOr is not a member and must not be validated as bitmap input.
		{"pos/bitmapor-member-plus-initplan-child", gUnder(gHeap(gBitmapSet("BitmapOr", valid("Member"),
			gNode{"Node Type": "Result", "Parent Relationship": "InitPlan"}))), true},
		{"pos/index-scan-plain", gUnder(gIndexScan("(run_id = r.id)")), true},
		{"pos/index-scan-run_id-and-other", gUnder(gIndexScan("((run_id = r.id) AND (id > 5))")), true},

		{"neg/mixed-index-bitmapor", gUnder(gHeap(gBitmapSet("BitmapOr", valid("Member"), kindLeaf("Member")))), false},
		{"neg/mixed-index-bitmapand", gUnder(gHeap(gBitmapSet("BitmapAnd", valid("Member"), kindLeaf("Member")))), false},
		{"neg/run_id-on-right-bitmap", gUnder(gHeap(gBitmapLeaf(flInputIndex, "(id = r.run_id)", "Outer"))), false},
		{"neg/run_id-on-right-index-scan", gUnder(gIndexScan("(id = r.run_id)")), false},
		{"neg/bitmap-leaf-without-run_id", gUnder(gHeap(gBitmapLeaf(flInputIndex, "(id > 5)", "Outer"))), false},
		{"neg/bitmap-heap-no-children", gUnder(gHeap()), false},
		{"neg/bitmap-heap-empty-bitmapor", gUnder(gHeap(gBitmapSet("BitmapOr"))), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			problems := flInputScanProblems(c.plan)
			if c.ok && len(problems) != 0 {
				t.Errorf("expected no problems, got %v", problems)
			}
			if !c.ok && len(problems) == 0 {
				t.Errorf("expected at least one problem, got none")
			}
		})
	}
}
