package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/sweeper"
)

func fakePasses() []sweeper.Pass {
	noop := func(context.Context) (int64, error) { return 0, nil }
	return []sweeper.Pass{{Name: "first", Run: noop}, {Name: "usage_fold_materialize", Run: noop}}
}

func passNames(ps []sweeper.Pass) []string {
	var n []string
	for _, p := range ps {
		n = append(n, p.Name)
	}
	return n
}

func TestWireAnalyticsPrecomputeOnPlacesPassBeforeUsageFold(t *testing.T) {
	got, sched := wireAnalyticsPrecompute(context.Background(), nil, 4*time.Hour, 0, fakePasses())
	if sched == nil {
		t.Fatal("no scheduler with the setting on")
	}
	want := []string{"first", "analytics_precompute", "usage_fold_materialize"}
	names := passNames(got)
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] || names[2] != want[2] {
		t.Fatalf("passes = %v, want %v", names, want)
	}
	if got[1].Run == nil {
		t.Fatal("the pass has no Run")
	}
}

func TestWireAnalyticsPrecomputeOffRegistersNothing(t *testing.T) {
	got, sched := wireAnalyticsPrecompute(context.Background(), nil, 0, 0, fakePasses())
	if sched != nil {
		t.Fatal("a scheduler was constructed with the setting off")
	}
	if names := passNames(got); len(names) != 2 || names[0] != "first" || names[1] != "usage_fold_materialize" {
		t.Fatalf("passes = %v, want the input unchanged", names)
	}
}

// The scheduler's sections are unexported, so pin from source that the wiring registers the whole
// handler registry (spend, reliability, capacity, quality, flow) and not Spend alone. The registry
// itself (names, order, key counts) is pinned in package handler.
func TestWireAnalyticsPrecomputeRegistersAllTimeSections(t *testing.T) {
	src, err := os.ReadFile("analytics_precompute_wiring.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "handler.AllTimeSections(historyRetention)") || strings.Contains(string(src), "BuildAllTimeSpendDocs") {
		t.Fatal("wireAnalyticsPrecompute must register handler.AllTimeSections(historyRetention) and no single section")
	}
}

// main.go is not unit-testable end to end, so pin from source that run() wires the scheduler
// through wireAnalyticsPrecompute with the process context and the sweep slice, and joins it at
// shutdown.
func TestMainWiresAnalyticsPrecomputeAndWait(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	for _, want := range []string{
		"= wireAnalyticsPrecompute(ctx, pool, cfg.AnalyticsSnapshotInterval, cfg.HistoryRetention, sweepPasses)",
		"analyticsPrecompute.Stop()",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("main.go lacks %q", want)
		}
	}
	// Shutdown order: cancel the process context, join the background goroutines, then join the
	// precompute build (which holds a pooled connection) before the pool closes.
	stopAt := strings.Index(text, "stop() // cancel ctx")
	bgWait := strings.Index(text, "bgWG.Wait()")
	preWait := strings.LastIndex(text, "analyticsPrecompute.Stop()")
	if stopAt < 0 || bgWait < 0 || preWait < 0 || stopAt >= bgWait || bgWait >= preWait {
		t.Errorf("shutdown order must be stop(), bgWG.Wait(), analyticsPrecompute.Stop() (got %d, %d, %d)", stopAt, bgWait, preWait)
	}
	// Early error returns bypass the shutdown path: a defer registered after the pool's deferred
	// Close (so it runs before it) must cancel and join the scheduler.
	deferAt := strings.Index(text, "\t\tdefer func() {\n\t\t\tstop()\n\t\t\tanalyticsPrecompute.Stop()\n\t\t}()")
	poolClose := strings.Index(text, "defer pool.Close()")
	if deferAt < 0 || poolClose < 0 || deferAt < poolClose {
		t.Errorf("a deferred stop()+analyticsPrecompute.Stop() must be registered after defer pool.Close() (defer %d, pool close %d)", deferAt, poolClose)
	}
	wire := strings.Index(text, "wireAnalyticsPrecompute(ctx")
	newSweeper := strings.Index(text, "sweeper.New(wsvc, cfg.SweepInterval, sweepPasses...)")
	if wire < 0 || newSweeper < 0 || wire > newSweeper {
		t.Errorf("wireAnalyticsPrecompute must run before sweeper.New (wire %d, new %d)", wire, newSweeper)
	}
	checkAnalyticsPrecomputeSchedulerAST(t)
}

// checkAnalyticsPrecomputeSchedulerAST pins the scheduler handle's data flow in main.go: the call to
// wireAnalyticsPrecompute binds its second result to a named variable, nothing else reassigns that
// variable (a discarded or overwritten handle would make every Stop a nil no-op or stop the wrong
// scheduler), and Stop is called both in the deferred early-return cleanup and on the normal
// shutdown path.
func checkAnalyticsPrecomputeSchedulerAST(t *testing.T) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	isWire := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		id, ok := call.Fun.(*ast.Ident)
		return ok && id.Name == "wireAnalyticsPrecompute"
	}
	var wires []*ast.AssignStmt
	ast.Inspect(file, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok && len(a.Rhs) == 1 && isWire(a.Rhs[0]) {
			wires = append(wires, a)
		}
		return true
	})
	if len(wires) != 1 {
		t.Fatalf("main.go has %d assignments from wireAnalyticsPrecompute, want exactly 1", len(wires))
	}
	if len(wires[0].Lhs) != 2 {
		t.Fatalf("the wireAnalyticsPrecompute assignment has %d results on the left, want 2", len(wires[0].Lhs))
	}
	handle, ok := wires[0].Lhs[1].(*ast.Ident)
	if !ok || handle.Name == "_" {
		t.Fatalf("the scheduler result of wireAnalyticsPrecompute must be bound to a named variable, got %T %v", wires[0].Lhs[1], wires[0].Lhs[1])
	}
	x := handle.Name

	// No other assignment (any operator) may write the handle; its only other mention on the left
	// of an assignment is the var declaration, which is not an AssignStmt.
	assigns := 0
	ast.Inspect(file, func(n ast.Node) bool {
		switch a := n.(type) {
		case *ast.AssignStmt:
			for _, l := range a.Lhs {
				if id, ok := ast.Unparen(l).(*ast.Ident); ok && id.Name == x {
					assigns++
				}
			}
		case *ast.RangeStmt:
			// `for x = range ...` (Tok ASSIGN) writes the handle on every iteration.
			if a.Tok == token.ASSIGN {
				for _, e := range []ast.Expr{a.Key, a.Value} {
					if e == nil {
						continue
					}
					if id, ok := ast.Unparen(e).(*ast.Ident); ok && id.Name == x {
						assigns++
					}
				}
			}
		}
		return true
	})
	if assigns != 1 {
		t.Errorf("%s is assigned %d times in main.go, want only by the wireAnalyticsPrecompute call", x, assigns)
	}
	// Taking the handle's address (parenthesised or not) would let a write through the pointer (p := &x; *p = nil) bypass the
	// assignment count above, so it is refused outright.
	ast.Inspect(file, func(n ast.Node) bool {
		if u, ok := n.(*ast.UnaryExpr); ok && u.Op == token.AND {
			if id, ok := ast.Unparen(u.X).(*ast.Ident); ok && id.Name == x {
				t.Errorf("main.go takes the address of %s at %s; the handle must only be written by the wireAnalyticsPrecompute call", x, fset.Position(u.Pos()))
			}
		}
		return true
	})

	// The handle name must be declared exactly once in the file (the `var` before the wire call). An
	// inner-scope redeclaration (var, :=, a parameter or result, a range variable) would make a later
	// Stop (for example the final shutdown one, or the deferred literal's) call a different, nil
	// variable while the assignment-count check above still passes.
	var decls []token.Pos
	declare := func(id *ast.Ident) {
		if id != nil && id.Name == x {
			decls = append(decls, id.Pos())
		}
	}
	declareFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, nm := range f.Names {
				declare(nm)
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.ValueSpec:
			for _, nm := range d.Names {
				declare(nm)
			}
		case *ast.AssignStmt:
			if d.Tok == token.DEFINE {
				for _, l := range d.Lhs {
					if id, ok := l.(*ast.Ident); ok {
						declare(id)
					}
				}
			}
		case *ast.FuncDecl:
			declareFields(d.Type.Params)
			declareFields(d.Type.Results)
		case *ast.FuncLit:
			declareFields(d.Type.Params)
			declareFields(d.Type.Results)
		case *ast.RangeStmt:
			if d.Tok == token.DEFINE {
				if id, ok := d.Key.(*ast.Ident); ok {
					declare(id)
				}
				if id, ok := d.Value.(*ast.Ident); ok {
					declare(id)
				}
			}
		}
		return true
	})
	if len(decls) != 1 {
		var at []string
		for _, p := range decls {
			at = append(at, fset.Position(p).String())
		}
		t.Errorf("%s is declared %d times in main.go (%s), want exactly 1: a shadowing declaration would make a Stop call a different variable", x, len(decls), strings.Join(at, ", "))
	}

	isStop := func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok {
			n = ast.Unparen(e) // a parenthesised statement `(x.Stop())` is still a Stop call
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		// Unparen both the callee and the receiver, so `(x).Stop()` or `(x.Stop)()` still match.
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Stop" {
			return false
		}
		id, ok := ast.Unparen(sel.X).(*ast.Ident)
		return ok && id.Name == x
	}
	// Statements that are directly in the body of `if <x> != nil { ... }` (no init, no else; the
	// condition matched exactly): a reversed or widened guard would run Stop on a nil handle or
	// skip it on a live one.
	guarded := map[ast.Stmt]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || ifs.Init != nil || ifs.Else != nil {
			return true
		}
		cond, ok := ifs.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ {
			return true
		}
		l, lok := ast.Unparen(cond.X).(*ast.Ident)
		r, rok := ast.Unparen(cond.Y).(*ast.Ident)
		if lok && rok && l.Name == x && r.Name == "nil" {
			for _, st := range ifs.Body.List {
				guarded[st] = true
			}
		}
		return true
	})
	// Every defer anywhere in the file (function literals included) that stops the scheduler, either
	// directly (`defer x.Stop()`) or through a function literal whose body calls x.Stop(), must be
	// directly inside the nil guard; each offender is reported on its own. A guarded defer literal
	// that also calls stop() is the early-return cleanup, and one must exist.
	validDefer := false
	ast.Inspect(file, func(n ast.Node) bool {
		d, ok := n.(*ast.DeferStmt)
		if !ok {
			return true
		}
		stop, cancel := isStop(d.Call), false
		if lit, ok := ast.Unparen(d.Call.Fun).(*ast.FuncLit); ok {
			ast.Inspect(lit.Body, func(m ast.Node) bool {
				if isStop(m) {
					stop = true
				}
				if c, ok := m.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "stop" {
						cancel = true
					}
				}
				return true
			})
		}
		if !stop {
			return true
		}
		if !guarded[d] {
			t.Errorf("the deferred %s.Stop() at %s must be directly inside `if %s != nil { ... }`", x, fset.Position(d.Pos()), x)
			return true
		}
		if cancel {
			validDefer = true
		}
		return true
	})
	if !validDefer {
		t.Errorf("no guarded deferred func literal calls both stop() and %s.Stop()", x)
	}
	// Stop on the normal shutdown path: a call that is not inside any function literal. Each such
	// call statement must be directly inside `if x != nil { ... }`.
	topLevelStop := false
	var walk func(n ast.Node, inLit bool)
	walk = func(n ast.Node, inLit bool) {
		ast.Inspect(n, func(m ast.Node) bool {
			if m == nil || m == n {
				return true
			}
			if lit, ok := m.(*ast.FuncLit); ok {
				walk(lit.Body, true)
				return false
			}
			if inLit {
				return true
			}
			// A go statement evaluates its receiver at once, so an unguarded `go x.Stop()` would call
			// Stop on the nil handle; it must be guarded like a plain call. Defers are checked once,
			// in the defer scan above.
			var st ast.Stmt
			switch s := m.(type) {
			case *ast.ExprStmt:
				if isStop(s.X) {
					st = s
				}
			case *ast.GoStmt:
				if isStop(s.Call) {
					st = s
				}
			}
			if st != nil {
				if _, plain := st.(*ast.ExprStmt); plain {
					topLevelStop = true
				}
				if !guarded[st] {
					t.Errorf("%s.Stop() at %s must be directly inside `if %s != nil { ... }`", x, fset.Position(st.Pos()), x)
				}
			}
			return true
		})
	}
	walk(file, false)
	if !topLevelStop {
		t.Errorf("%s.Stop() is never called outside a function literal: the normal shutdown path would not join the build", x)
	}
}
