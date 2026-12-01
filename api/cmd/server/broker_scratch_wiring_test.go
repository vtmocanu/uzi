package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"testing"
)

// main.go is not unit-testable end to end, so this pins the broker scratch wiring from source, as
// TestMainWiresUsageFolderPassAndWait does for the usage folder: run calls configureBrokerScratch
// exactly once, as a top-level statement before every workersvc.New, and defers the Close of the
// scratch it returns. Without the call, production would silently publish on the broker's
// unconfigured per-process temporary directory, which has no crash reclaim and no lock.
func TestMainWiresBrokerScratchBootAndClose(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range brokerScratchWiringViolations(string(src)) {
		t.Error(v)
	}
}

// brokerScratchWiringViolations reports how func run in src departs from the wiring above: more or
// fewer than one configureBrokerScratch call, a call that is not the right-hand side of a top-level
// `<scratch>, err := configureBrokerScratch(...)` statement, a workersvc.New (or none) that does
// not follow it, and no top-level defer after it that calls <scratch>.Close.
func brokerScratchWiringViolations(src string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, 0)
	if err != nil {
		return []string{"parse: " + err.Error()}
	}
	var run *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "run" && fn.Body != nil {
			run = fn
		}
	}
	if run == nil {
		return []string{"func run not found"}
	}

	// Every call in run, nested ones included, so a second or conditional boot is counted.
	var configureCalls, newCalls []*ast.CallExpr
	ast.Inspect(run.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch f := call.Fun.(type) {
		case *ast.Ident:
			if f.Name == "configureBrokerScratch" {
				configureCalls = append(configureCalls, call)
			}
		case *ast.SelectorExpr:
			if x, ok := f.X.(*ast.Ident); ok && x.Name == "workersvc" && f.Sel.Name == "New" {
				newCalls = append(newCalls, call)
			}
		}
		return true
	})
	if len(configureCalls) != 1 {
		return []string{fmt.Sprintf("run calls configureBrokerScratch %d times, want exactly 1", len(configureCalls))}
	}
	if len(newCalls) == 0 {
		return []string{"run has no workersvc.New call: the order check against it would pass vacuously"}
	}

	// The boot must be a top-level statement: nested in an if, for or func literal it could silently
	// not run on the path that reaches the workersvc.
	var scratchVar string
	configureIdx := -1
	for i, st := range run.Body.List {
		as, ok := st.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 2 || len(as.Rhs) != 1 || as.Rhs[0] != ast.Expr(configureCalls[0]) {
			continue
		}
		if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
			scratchVar, configureIdx = id.Name, i
		}
	}
	if configureIdx < 0 {
		return []string{"run: configureBrokerScratch must be the right-hand side of a top-level `<scratch>, err := configureBrokerScratch(...)` statement"}
	}

	var out []string
	bootEnd := run.Body.List[configureIdx].End()
	for _, c := range newCalls {
		if c.Pos() < bootEnd {
			out = append(out, fmt.Sprintf("workersvc.New at %s is built before configureBrokerScratch: its publishes would run on the unconfigured scratch", fset.Position(c.Pos())))
		}
	}

	// The Close must be deferred at the top level after the boot, directly or inside a deferred
	// func literal, so it runs when run returns.
	deferred := false
	for _, st := range run.Body.List[configureIdx+1:] {
		ds, ok := st.(*ast.DeferStmt)
		if !ok {
			continue
		}
		ast.Inspect(ds.Call, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Close" {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == scratchVar {
					deferred = true
				}
			}
			return true
		})
	}
	if !deferred {
		out = append(out, "run has no top-level defer after configureBrokerScratch that calls "+scratchVar+".Close()")
	}
	return out
}
