package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/sweeper"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type recordingSetter struct{ got workersvc.RunLifecycle }

func (r *recordingSetter) SetLifecycle(l workersvc.RunLifecycle) { r.got = l }

type recordingLifecycle struct{ ids []uuid.UUID }

func (r *recordingLifecycle) Notify(id uuid.UUID, _ string) { r.ids = append(r.ids, id) }

type fakeFold struct {
	recordingLifecycle
	passCalls int
	passN     int64
}

func (f *fakeFold) Pass(context.Context) (int64, error) { f.passCalls++; return f.passN, nil }

func TestWireUsageFolderInstallsTeeAndReturnsThePass(t *testing.T) {
	svc := &recordingSetter{}
	board := &recordingLifecycle{}
	folder := &fakeFold{passN: 7}

	pass := wireUsageFolder(svc, board, folder)

	if svc.got == nil {
		t.Fatal("SetLifecycle was never called")
	}
	id := uuid.New()
	svc.got.Notify(id, "completed")
	if len(board.ids) != 1 || board.ids[0] != id {
		t.Fatalf("existing lifecycle not reached: %v", board.ids)
	}
	if len(folder.ids) != 1 || folder.ids[0] != id {
		t.Fatalf("usage folder not reached: %v", folder.ids)
	}

	if pass.Name != "usage_fold_materialize" {
		t.Fatalf("pass name = %q", pass.Name)
	}
	if pass.Run == nil {
		t.Fatal("returned pass has no Run: the safety net would never run")
	}
	n, err := pass.Run(context.Background())
	if err != nil || n != 7 || folder.passCalls != 1 {
		t.Fatalf("pass.Run = (%d, %v) with %d folder Pass calls, want the folder's Pass (7, nil, 1)", n, err, folder.passCalls)
	}
}

func TestWireUsageFolderToleratesNoExistingLifecycle(t *testing.T) {
	svc := &recordingSetter{}
	folder := &fakeFold{}
	wireUsageFolder(svc, nil, folder)
	svc.got.Notify(uuid.New(), "failed")
	if len(folder.ids) != 1 {
		t.Fatalf("usage folder not reached without an existing lifecycle: %v", folder.ids)
	}
}

// main.go is not unit-testable end to end, so this pins its usage-fold wiring from source:
// wireUsageFolder is called, the pass it returns is the last element of the pass slice given to
// sweeper.New (dropping it silently disables the safety net), and the same folder's Wait is called at shutdown.
func TestMainWiresUsageFolderPassAndWait(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var passVar, folderVar string
	// main.go builds the passes as the `sweepPasses` slice literal, lets wireAnalyticsPrecompute
	// insert before its last element, and spreads it into sweeper.New.
	sweepPassesLast, sweeperSpread := "", ""
	waited := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
				if l, ok := x.Lhs[0].(*ast.Ident); ok && l.Name == "sweepPasses" {
					if lit, ok := x.Rhs[0].(*ast.CompositeLit); ok && len(lit.Elts) > 0 {
						if id, ok := lit.Elts[len(lit.Elts)-1].(*ast.Ident); ok {
							sweepPassesLast = id.Name
						}
					}
				}
				if call, ok := x.Rhs[0].(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "wireUsageFolder" && len(call.Args) == 3 {
						if l, ok := x.Lhs[0].(*ast.Ident); ok {
							passVar = l.Name
						}
						if a, ok := call.Args[2].(*ast.Ident); ok {
							folderVar = a.Name
						}
					}
				}
			}
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			recv, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if recv.Name == "sweeper" && sel.Sel.Name == "New" && x.Ellipsis.IsValid() {
				if id, ok := x.Args[len(x.Args)-1].(*ast.Ident); ok {
					sweeperSpread = id.Name
				}
			}
			if sel.Sel.Name == "Wait" {
				waited[recv.Name] = true
			}
		}
		return true
	})
	if passVar == "" || folderVar == "" {
		t.Fatalf("main.go does not call wireUsageFolder with an identifier folder (pass=%q folder=%q)", passVar, folderVar)
	}
	if sweeperSpread != "sweepPasses" {
		t.Errorf("sweeper.New must spread the sweepPasses slice (got %q)", sweeperSpread)
	}
	if sweepPassesLast != passVar {
		t.Errorf("the usage-fold pass (%s) must be the LAST element of the sweepPasses literal so its slow lanes delay no other extra pass; last is %q", passVar, sweepPassesLast)
	}
	if !waited[folderVar] {
		t.Errorf("%s.Wait is never called in main.go: in-flight usage-fold kicks would not be drained at shutdown", folderVar)
	}
	if passVar != "" {
		checkSweepPassesFlow(t, fset, file, passVar)
	}
}

// checkSweepPassesFlow pins how the sweepPasses slice reaches sweeper.New, inside the function that
// builds it: the literal flows only into the single wireAnalyticsPrecompute call (as its fourth
// argument, whole) and back out of it, and that result is what sweeper.New spreads. Any other
// reference after the literal, including after sweeper.New, which keeps the caller's slice (an alias,
// a slice or index expression, an append, a swap, a helper argument), could reorder or truncate the
// passes and fails. It then replays the
// literal's elements through the real wireAnalyticsPrecompute and asserts the complete output.
func checkSweepPassesFlow(t *testing.T, fset *token.FileSet, file *ast.File, passVar string) {
	t.Helper()
	isSweepPasses := func(e ast.Expr) (*ast.Ident, bool) {
		id, ok := e.(*ast.Ident)
		return id, ok && id.Name == "sweepPasses"
	}
	var fn *ast.FuncDecl
	var lit *ast.CompositeLit
	var litAssign *ast.AssignStmt
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil || fd.Recv != nil || fd.Name.Name != "run" {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			a, ok := n.(*ast.AssignStmt)
			if !ok || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
				return true
			}
			if _, ok := isSweepPasses(a.Lhs[0]); !ok {
				return true
			}
			if c, ok := a.Rhs[0].(*ast.CompositeLit); ok {
				fn, lit, litAssign = fd, c, a
			}
			return true
		})
	}
	if fn == nil || lit == nil {
		t.Fatal("main.go's run() has no statement that builds the sweepPasses slice literal")
	}

	var wireCalls, newCalls []*ast.CallExpr
	var wireAssign *ast.AssignStmt
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				if c, ok := x.Rhs[0].(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "wireAnalyticsPrecompute" {
						wireAssign = x
					}
				}
			}
		case *ast.CallExpr:
			switch f := x.Fun.(type) {
			case *ast.Ident:
				if f.Name == "wireAnalyticsPrecompute" {
					wireCalls = append(wireCalls, x)
				}
			case *ast.SelectorExpr:
				if id, ok := f.X.(*ast.Ident); ok && id.Name == "sweeper" && f.Sel.Name == "New" {
					newCalls = append(newCalls, x)
				}
			}
		}
		return true
	})
	if len(wireCalls) != 1 || wireAssign == nil {
		t.Fatalf("the function building sweepPasses has %d wireAnalyticsPrecompute calls (assigned: %v), want exactly 1", len(wireCalls), wireAssign != nil)
	}
	if len(newCalls) != 1 {
		t.Fatalf("the function building sweepPasses has %d sweeper.New calls, want exactly 1", len(newCalls))
	}
	wire, newCall := wireCalls[0], newCalls[0]
	if len(wireAssign.Lhs) < 1 || len(wire.Args) != 4 || len(newCall.Args) < 1 || !newCall.Ellipsis.IsValid() {
		t.Fatalf("unexpected call shapes: wire lhs=%d args=%d, sweeper.New args=%d ellipsis=%v", len(wireAssign.Lhs), len(wire.Args), len(newCall.Args), newCall.Ellipsis.IsValid())
	}
	lhs0, ok1 := isSweepPasses(wireAssign.Lhs[0])
	arg3, ok2 := isSweepPasses(wire.Args[3])
	spread, ok3 := isSweepPasses(newCall.Args[len(newCall.Args)-1])
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("wireAnalyticsPrecompute must be called as `sweepPasses, x = wireAnalyticsPrecompute(..., sweepPasses)` and sweeper.New must spread sweepPasses (first result ident=%v, fourth arg ident=%v, spread ident=%v)", ok1, ok2, ok3)
	}
	// Both statements must be direct elements of the function's top-level statement list, wire
	// first: nested in an if/for/switch/func literal either could silently not run.
	wireIdx, newIdx, litIdx := -1, -1, -1
	for i, st := range fn.Body.List {
		if st == ast.Stmt(litAssign) {
			litIdx = i
		}
		if a, ok := st.(*ast.AssignStmt); ok {
			if a == wireAssign {
				wireIdx = i
			}
			if len(a.Rhs) == 1 && a.Rhs[0] == ast.Expr(newCall) {
				newIdx = i
			}
		}
	}
	if wireIdx < 0 || newIdx < 0 || wireIdx >= newIdx {
		t.Fatalf("the wireAnalyticsPrecompute assignment and the `sweep := sweeper.New(...)` statement must both be top-level statements of the function, wire first (wire index %d, New index %d)", wireIdx, newIdx)
	}
	// The literal's assignment must also be a top-level statement before the wire call: inside a
	// conditional it could leave sweepPasses nil or unset on the path that reaches wire.
	if litIdx < 0 || litIdx >= wireIdx {
		t.Fatalf("the sweepPasses literal assignment must be a top-level statement of run() before the wireAnalyticsPrecompute assignment (literal index %d, wire index %d)", litIdx, wireIdx)
	}
	allowed := map[*ast.Ident]bool{lhs0: true, arg3: true, spread: true}
	// Every reference after the literal to the end of the function, not just up to sweeper.New:
	// sweeper.New keeps the caller's slice without copying, so a swap or reslice placed right after
	// the call would still reorder the passes the sweeper runs.
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Name != "sweepPasses" || id.Pos() <= lit.Pos() {
			return true
		}
		if !allowed[id] {
			t.Errorf("sweepPasses is referenced at an unexpected place after its literal (%s)", fset.Position(id.Pos()))
		}
		return true
	})

	// Replay: one fake pass per literal element, in source order, named as main.go names it.
	noop := func(context.Context) (int64, error) { return 0, nil }
	var in []sweeper.Pass
	var names []string
	for i, el := range lit.Elts {
		name := "elem" + strconv.Itoa(i)
		switch e := el.(type) {
		case *ast.Ident:
			name = e.Name
		case *ast.CompositeLit:
			for _, f := range e.Elts {
				kv, ok := f.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Name" {
					if b, ok := kv.Value.(*ast.BasicLit); ok && b.Kind == token.STRING {
						if u, err := strconv.Unquote(b.Value); err == nil {
							name = u
						}
					}
				}
			}
		}
		names = append(names, name)
		in = append(in, sweeper.Pass{Name: name, Run: noop})
	}
	if len(in) < 2 || names[len(names)-1] != passVar {
		t.Fatalf("replay needs at least two passes ending in %q, got %v", passVar, names)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, sched := wireAnalyticsPrecompute(ctx, nil, 4*time.Hour, in)
	if sched == nil {
		t.Fatal("no scheduler with the setting on")
	}
	defer sched.Stop()
	want := append(append(append([]string{}, names[:len(names)-1]...), "analytics_precompute"), names[len(names)-1])
	gotNames := passNames(got)
	if len(gotNames) != len(want) {
		t.Fatalf("replayed passes = %v, want %v", gotNames, want)
	}
	for i := range want {
		if gotNames[i] != want[i] {
			t.Fatalf("replayed passes differ at %d: got %v, want %v", i, gotNames, want)
		}
	}
}
