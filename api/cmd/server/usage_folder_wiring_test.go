package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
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
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range shutdownWaitViolations(string(src), folderVar) {
		t.Error(v)
	}
	if passVar != "" {
		checkSweepPassesFlow(t, fset, file, passVar)
	}
}

// shutdownWaitViolations checks, from source, that func run drains the usage folder at shutdown
// as a reachable, bounded step. The top-level statement list of run must contain, in order:
//
//  0. var drainWG ... (the drain setup; a label on it is allowed)
//  1. drainWG.Wait()
//  2. <ctx>, <cancel> := context.WithTimeout(<anything>, usageFolderShutdownBudget)
//  3. go func() { defer close(<ch>); <first non-defer statement> }() where that statement is
//     <folderVar>.Wait(<ctx>), alone or as the Init of an if statement
//  4. <-<ch>
//  5. lifecycle.Wait()
//
// An unlaunched closure, a Wait nested in an inner closure or an if body, an early return before
// it inside the goroutine or at the top level of run (from the drain setup, the nearest top-level
// `var drainWG ...` before drainWG.Wait, which must exist, to lifecycle.Wait), a ctx not bound by
// the WithTimeout, or a receive on another channel are all reported. So are a ctx or channel name
// that is reassigned, ranged into or address-taken before the receive, a cancel reference before
// the receive (except a top-level `defer cancel()`), a channel not made by a top-level
// `<ch> := make(chan ...)`, a close or send on it before the receive, a close or send on it while
// the goroutine registers a defer other than its initial `defer close(<ch>)`, a launched literal
// with parameters or results, a goto that jumps over a required statement forward or backward, and
// a local declaration of usageFolderShutdownBudget (parameter, named result or earlier top-level
// statement of run) that shadows the package budget at the WithTimeout.
//
// Recorded limits, none detected: panic, os.Exit, log.Fatal, `select {}` and `for {}` that end or
// stall run before the drain, a close of the channel through an alias, and a WithTimeout whose
// parent is not the run's live context (any WithTimeout parent is accepted, so the already
// cancelled signal ctx would pass).
//
// Recorded limits, accepted or conservatively rejected by design: a budget declaration in a nested
// block, a range or init binding, or a func literal is out of scope at the WithTimeout and accepted;
// a drainWG not declared with `var` is rejected; channels are matched by name, so a same-named
// parameter or local inside a func literal invoked at defer registration is rejected; a factory
// computing the deferred function that returns its closure indirectly (`f := func() {...}; return
// f`), or that has a named result (its own defers could call the returned closure), is inspected
// in full and rejected on a close in that closure; and a factory in argument
// position (`defer func(f func()) { f() }(func() func() { return func() { close(done) } }())`) is
// inspected in full and rejected, though its returned closure only runs at exit. Only the budget is
// checked for local shadowing: a local redeclaration of the other names matched by spelling
// (close, make, context, drainWG, lifecycle) is not detected.
func shutdownWaitViolations(src, folderVar string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, 0)
	if err != nil {
		return []string{"parse: " + err.Error()}
	}
	var stmts []ast.Stmt
	var runFn *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "run" && fn.Body != nil {
			stmts, runFn = fn.Body.List, fn
		}
	}
	if stmts == nil {
		return []string{"func run not found"}
	}
	isMethodCall := func(e ast.Expr, recv, name string, nargs int) (*ast.CallExpr, bool) {
		call, ok := e.(*ast.CallExpr)
		if !ok || len(call.Args) != nargs {
			return nil, false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return nil, false
		}
		id, ok := sel.X.(*ast.Ident)
		return call, ok && id.Name == recv
	}
	exprCall := func(s ast.Stmt, recv, name string) bool {
		es, ok := s.(*ast.ExprStmt)
		if !ok {
			return false
		}
		_, ok = isMethodCall(es.X, recv, name, 0)
		return ok
	}
	next := func(from int, pred func(ast.Stmt) bool) int {
		for i := from; i < len(stmts); i++ {
			if pred(stmts[i]) {
				return i
			}
		}
		return -1
	}
	drainIdx := next(0, func(s ast.Stmt) bool { return exprCall(s, "drainWG", "Wait") })
	if drainIdx < 0 {
		return []string{"run: top-level drainWG.Wait() not found"}
	}
	// unlabel strips the labels off a top-level statement: `L: var x T` still declares x in run's
	// body block.
	unlabel := func(s ast.Stmt) ast.Stmt {
		for {
			ls, ok := s.(*ast.LabeledStmt)
			if !ok {
				return s
			}
			s = ls.Stmt
		}
	}
	// declNames lists the names a top-level statement declares in run's body block.
	declNames := func(s ast.Stmt) []string {
		var names []string
		switch x := unlabel(s).(type) {
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE {
				for _, l := range x.Lhs {
					if id, ok := l.(*ast.Ident); ok {
						names = append(names, id.Name)
					}
				}
			}
		case *ast.DeclStmt:
			if gd, ok := x.Decl.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					switch v := sp.(type) {
					case *ast.ValueSpec:
						for _, nm := range v.Names {
							names = append(names, nm.Name)
						}
					case *ast.TypeSpec:
						names = append(names, v.Name.Name)
					}
				}
			}
		}
		return names
	}
	// The return scan below starts at the drain setup, the nearest top-level `var drainWG ...`
	// before drainWG.Wait(): a return after the drain is set up but before it is waited skips it.
	declIdx := -1
	for i := drainIdx - 1; i >= 0 && declIdx < 0; i-- {
		ds, ok := unlabel(stmts[i]).(*ast.DeclStmt)
		if !ok {
			continue
		}
		if gd, ok := ds.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR && slices.Contains(declNames(stmts[i]), "drainWG") {
			declIdx = i
		}
	}
	if declIdx < 0 {
		return []string{"run: top-level `var drainWG sync.WaitGroup` not found before drainWG.Wait()"}
	}
	var ctxName, cancelName string
	ctxIdx := next(drainIdx+1, func(s ast.Stmt) bool {
		as, ok := s.(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 2 || len(as.Rhs) != 1 {
			return false
		}
		c, ok1 := as.Lhs[0].(*ast.Ident)
		cn, ok2 := as.Lhs[1].(*ast.Ident)
		call, ok3 := isMethodCall(as.Rhs[0], "context", "WithTimeout", 2)
		if !ok1 || !ok2 || !ok3 {
			return false
		}
		if b, ok := call.Args[1].(*ast.Ident); !ok || b.Name != "usageFolderShutdownBudget" {
			return false
		}
		ctxName = c.Name
		cancelName = cn.Name
		return true
	})
	if ctxIdx < 0 {
		return []string{"run: no `ctx, cancel := context.WithTimeout(..., usageFolderShutdownBudget)` after drainWG.Wait()"}
	}
	// The budget is matched by spelling, so a local declaration of that name in scope at the
	// WithTimeout would replace the package budget. The call sits in a top-level statement of run, so
	// by block scoping the only local declarations in scope there are run's parameters and named
	// results and the earlier top-level statements of its body (range, if/for/switch init, nested
	// block and func literal bindings end before it).
	const budget = "usageFolderShutdownBudget"
	shadowed := false
	for _, fl := range []*ast.FieldList{runFn.Type.Params, runFn.Type.Results} {
		if fl == nil {
			continue
		}
		for _, f := range fl.List {
			for _, nm := range f.Names {
				shadowed = shadowed || nm.Name == budget
			}
		}
	}
	for _, st := range stmts[:ctxIdx] {
		shadowed = shadowed || slices.Contains(declNames(st), budget)
	}
	if shadowed {
		return []string{"run: usageFolderShutdownBudget is declared locally in run and shadows the package budget at the WithTimeout"}
	}
	// waitStmt returns "" when s is <folderVar>.Wait(<ctxName>), alone or as an if Init, else why not.
	waitStmt := func(s ast.Stmt) string {
		var e ast.Expr
		switch x := s.(type) {
		case *ast.ExprStmt:
			e = x.X
		case *ast.IfStmt:
			as, ok := x.Init.(*ast.AssignStmt)
			if !ok || len(as.Rhs) != 1 {
				return "its first non-defer statement is not the folder Wait"
			}
			e = as.Rhs[0]
		default:
			return "its first non-defer statement is not the folder Wait"
		}
		call, ok := isMethodCall(e, folderVar, "Wait", 1)
		if !ok {
			return "its first non-defer statement is not the folder Wait"
		}
		if a, ok := call.Args[0].(*ast.Ident); !ok || a.Name != ctxName {
			return "the folder Wait ctx is not the WithTimeout ctx " + ctxName
		}
		return ""
	}
	var chName, goWhy string
	goIdx := next(ctxIdx+1, func(s ast.Stmt) bool {
		gs, ok := s.(*ast.GoStmt)
		if !ok || len(gs.Call.Args) != 0 {
			return false
		}
		lit, ok := gs.Call.Fun.(*ast.FuncLit)
		if !ok || len(lit.Body.List) < 2 {
			return false
		}
		ds, ok := lit.Body.List[0].(*ast.DeferStmt)
		if !ok || len(ds.Call.Args) != 1 {
			return false
		}
		if f, ok := ds.Call.Fun.(*ast.Ident); !ok || f.Name != "close" {
			return false
		}
		ch, ok := ds.Call.Args[0].(*ast.Ident)
		if !ok {
			return false
		}
		for _, st := range lit.Body.List[1:] {
			if _, isDefer := st.(*ast.DeferStmt); isDefer {
				continue
			}
			if goWhy = waitStmt(st); goWhy != "" {
				return false
			}
			chName = ch.Name
			return true
		}
		return false
	})
	if goIdx < 0 {
		return []string{"run: no launched `go func() { defer close(ch); <folder>.Wait(ctx) ... }()` whose first non-defer statement is the folder Wait with the bounded ctx (" + goWhy + ")"}
	}
	recvIdx := next(goIdx+1, func(s ast.Stmt) bool {
		es, ok := s.(*ast.ExprStmt)
		if !ok {
			return false
		}
		u, ok := es.X.(*ast.UnaryExpr)
		if !ok || u.Op != token.ARROW {
			return false
		}
		id, ok := u.X.(*ast.Ident)
		return ok && id.Name == chName
	})
	if recvIdx < 0 {
		return []string{"run: no top-level receive `<-" + chName + "` after the launching go statement"}
	}
	lcIdx := next(recvIdx+1, func(s ast.Stmt) bool { return exprCall(s, "lifecycle", "Wait") })
	if lcIdx < 0 {
		return []string{"run: top-level lifecycle.Wait() not found after the folder drain receive"}
	}
	// isName unwraps parentheses: Go accepts (done) = nil and &(done) as the same name.
	isName := func(e ast.Expr, name string) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		return ok && id.Name == name
	}
	// rebinds reports whether any statement in list assigns to name (any assignment, also inside
	// a func literal), uses it as a range Key/Value, or takes its address.
	rebinds := func(list []ast.Stmt, name string) bool {
		found := false
		for _, st := range list {
			ast.Inspect(st, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						if isName(l, name) {
							found = true
						}
					}
				case *ast.RangeStmt:
					if (x.Key != nil && isName(x.Key, name)) || (x.Value != nil && isName(x.Value, name)) {
						found = true
					}
				case *ast.UnaryExpr:
					if x.Op == token.AND && isName(x.X, name) {
						found = true
					}
				}
				return !found
			})
		}
		return found
	}
	// The bounded ctx must reach the Wait unchanged: no assignment, range binding or address-of
	// of its name between the WithTimeout and the receive.
	if rebinds(stmts[ctxIdx+1:recvIdx], ctxName) {
		return []string{"run: the WithTimeout ctx " + ctxName + " is reassigned before the folder Wait (assignment, range binding or address-of)"}
	}
	// The cancel func must not run before the receive: a cancel fired early would cut the Wait
	// short. Only a top-level `defer cancel()` of run is allowed there.
	if cancelName != "" && cancelName != "_" {
		for _, st := range stmts[ctxIdx+1 : recvIdx] {
			if ds, ok := st.(*ast.DeferStmt); ok && len(ds.Call.Args) == 0 && isName(ds.Call.Fun, cancelName) {
				continue
			}
			used := false
			ast.Inspect(st, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == cancelName {
					used = true
				}
				return !used
			})
			if used {
				return []string{"run: the WithTimeout cancel " + cancelName + " is referenced before the folder receive"}
			}
		}
	}
	// The channel binding: the receive must wait on the channel the goroutine closes, so the name
	// must be defined by a top-level `<ch> := make(chan ...)` between the WithTimeout and the
	// launch and left alone from the launch to the receive.
	if lit := stmts[goIdx].(*ast.GoStmt).Call.Fun.(*ast.FuncLit); lit.Type.Params.NumFields() > 0 || lit.Type.Results.NumFields() > 0 {
		return []string{"run: the launched func literal must have no parameters or results"}
	}
	madeCh := false
	makeIdx := -1
	for i := ctxIdx + 1; i < goIdx; i++ {
		as, ok := stmts[i].(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !isName(as.Lhs[0], chName) {
			continue
		}
		if call, ok := as.Rhs[0].(*ast.CallExpr); ok && isName(call.Fun, "make") && len(call.Args) > 0 {
			_, isChan := call.Args[0].(*ast.ChanType)
			if isChan && !madeCh {
				madeCh, makeIdx = true, i
			}
		}
	}
	if !madeCh {
		return []string{"run: the channel " + chName + " is not defined by a top-level `" + chName + " := make(chan ...)` between the WithTimeout and the launch"}
	}
	for _, st := range stmts[makeIdx+1 : recvIdx] {
		redeclared := false
		switch x := st.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE {
				for _, l := range x.Lhs {
					redeclared = redeclared || isName(l, chName)
				}
			}
		case *ast.DeclStmt:
			if gd, ok := x.Decl.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					if vs, ok := sp.(*ast.ValueSpec); ok {
						for _, nm := range vs.Names {
							redeclared = redeclared || nm.Name == chName
						}
					}
				}
			}
		}
		if redeclared {
			return []string{"run: the channel " + chName + " is redeclared between its make and the receive"}
		}
	}
	if rebinds(stmts[makeIdx+1:recvIdx], chName) {
		return []string{"run: the channel " + chName + " is reassigned between its make and the receive (assignment, range binding or address-of)"}
	}
	// touchesCh reports whether n closes or sends on the channel, not descending into the func
	// literals in skip.
	touchesCh := func(n ast.Node, skip map[*ast.FuncLit]bool) bool {
		closedOrSent := false
		ast.Inspect(n, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				if skip[x] {
					return false
				}
			case *ast.CallExpr:
				if isName(x.Fun, "close") && len(x.Args) == 1 && isName(x.Args[0], chName) {
					closedOrSent = true
				}
			case *ast.SendStmt:
				if isName(x.Chan, chName) {
					closedOrSent = true
				}
			}
			return !closedOrSent
		})
		return closedOrSent
	}
	// registersEarly reports whether a defer closes or sends on the channel in what is evaluated
	// when it is registered: its function expression and arguments. A deferred closure body, and a
	// closure value passed straight to the deferred call, run at exit and are not inspected; so is a
	// func literal returned directly by a factory (with no named result) that computes the deferred
	// function. Everything
	// else, nested func literals included, is inspected, since it may run at registration.
	registersEarly := func(ds *ast.DeferStmt) bool {
		switch f := ast.Unparen(ds.Call.Fun).(type) {
		case *ast.FuncLit:
		case *ast.CallExpr:
			factory, ok := ast.Unparen(f.Fun).(*ast.FuncLit)
			if !ok {
				if touchesCh(f, nil) {
					return true
				}
				break
			}
			// A directly returned literal is exempt only when the factory has no named result: a
			// named result holds the returned closure while the factory's own defers run, so they
			// could call it during registration.
			named := false
			if factory.Type.Results != nil {
				for _, r := range factory.Type.Results.List {
					named = named || len(r.Names) > 0
				}
			}
			returned := map[*ast.FuncLit]bool{}
			ast.Inspect(factory.Body, func(n ast.Node) bool {
				if named {
					return false
				}
				switch x := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.ReturnStmt:
					for _, r := range x.Results {
						if rl, ok := ast.Unparen(r).(*ast.FuncLit); ok {
							returned[rl] = true
						}
					}
				}
				return true
			})
			if touchesCh(factory.Body, returned) {
				return true
			}
			for _, a := range f.Args {
				if touchesCh(a, nil) {
					return true
				}
			}
		default:
			if touchesCh(f, nil) {
				return true
			}
		}
		for _, a := range ds.Call.Args {
			if _, isLit := ast.Unparen(a).(*ast.FuncLit); !isLit && touchesCh(a, nil) {
				return true
			}
		}
		return false
	}
	for i := makeIdx + 1; i < recvIdx; i++ {
		if i == goIdx {
			// The goroutine body closes the channel by design, through its initial defer. Every
			// other defer it registers (not those of nested func literals) must not close or send on
			// the channel while being registered: that runs before the deferred close, and before
			// the folder Wait when registered ahead of it.
			body := stmts[goIdx].(*ast.GoStmt).Call.Fun.(*ast.FuncLit).Body
			early := false
			ast.Inspect(body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.DeferStmt:
					// registersEarly never flags `defer close(<ch>)` (its Fun and argument are
					// bare names); excluding the initial defer is defensive.
					if x != body.List[0] && registersEarly(x) {
						early = true
					}
				}
				return !early
			})
			if early {
				return []string{"run: the launched goroutine closes or sends on " + chName + " while registering a defer"}
			}
			continue
		}
		if touchesCh(stmts[i], nil) {
			return []string{"run: the channel " + chName + " is closed or sent on between its make and the receive"}
		}
	}
	// A goto outside func literals may not jump over a required statement in either direction:
	// forward from before it to a label after it (skipping it), or backward from after it to a label
	// before it (re-running it, e.g. relaunching the Wait after the channel is closed; a re-run of a
	// harmless step is rejected too). (A labeled break or continue stays within its statement.)
	labels := map[string]token.Pos{}
	var gotos []*ast.BranchStmt
	for _, st := range stmts {
		ast.Inspect(st, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.LabeledStmt:
				labels[x.Label.Name] = x.Label.Pos()
			case *ast.BranchStmt:
				if x.Tok == token.GOTO && x.Label != nil {
					gotos = append(gotos, x)
				}
			}
			return true
		})
	}
	for _, g := range gotos {
		to, ok := labels[g.Label.Name]
		if !ok {
			continue
		}
		for _, req := range []ast.Stmt{stmts[drainIdx], stmts[ctxIdx], stmts[goIdx], stmts[recvIdx], stmts[lcIdx]} {
			if g.Pos() < req.Pos() && to > req.End() {
				return []string{"run: goto " + g.Label.Name + " jumps over a required statement (drainWG.Wait, the WithTimeout, the launch, the receive or lifecycle.Wait)"}
			}
			if to < req.Pos() && g.Pos() > req.End() {
				return []string{"run: goto " + g.Label.Name + " jumps backward over a required statement (drainWG.Wait, the WithTimeout, the launch, the receive or lifecycle.Wait)"}
			}
		}
	}
	// Between `var drainWG ...` and lifecycle.Wait no return (outside a func literal) may skip the
	// drain. Returns before that declaration are startup and stay allowed.
	for _, st := range stmts[declIdx+1 : lcIdx] {
		returns := false
		ast.Inspect(st, func(n ast.Node) bool {
			switch n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				returns = true
			}
			return !returns
		})
		if returns {
			return []string{"run: a return between `var drainWG sync.WaitGroup` and lifecycle.Wait() can skip the usage-fold drain"}
		}
	}
	return nil
}

func TestShutdownWaitViolationsFixtures(t *testing.T) {
	base := map[string]string{
		"pre":    "",
		"decl":   "var drainWG sync.WaitGroup\n",
		"drain":  "drainWG.Wait()\n",
		"assign": "c, cancel := context.WithTimeout(context.Background(), usageFolderShutdownBudget)\n",
		"ch":     "done := make(chan struct{})\n",
		"launch": "go func() {\ndefer close(done)\nif err := usageFolder.Wait(c); err != nil {\nlog()\n}\n}()\n",
		"recv":   "<-done\n",
		"tail":   "cancel()\nlifecycle.Wait()\n",
	}
	build := func(over map[string]string) string {
		var b strings.Builder
		b.WriteString("package main\n" + over["pkg"] + "func run() error {\n")
		order := []string{"pre", "decl", "drain", "assign", "ch", "launch", "recv", "tail"}
		for _, k := range order {
			if v, ok := over[k]; ok {
				b.WriteString(v)
			} else {
				b.WriteString(base[k])
			}
		}
		b.WriteString("return nil\n}\n")
		return b.String()
	}
	if v := shutdownWaitViolations(build(nil), "usageFolder"); len(v) != 0 {
		t.Fatalf("good fixture rejected: %v", v)
	}
	if v := shutdownWaitViolations(build(map[string]string{"launch": "go func() {\ndefer close(done)\nusageFolder.Wait(c)\n}()\n"}), "usageFolder"); len(v) != 0 {
		t.Errorf("plain ExprStmt Wait fixture rejected: %v", v)
	}
	for name, over := range map[string]map[string]string{
		"top-level defer cancel":     {"ch": base["ch"] + "defer cancel()\n"},
		"labeled break before drain": {"drain": "outer:\nfor {\nbreak outer\n}\ndrainWG.Wait()\n"},
		"goto label after lifecycle": {"tail": "cancel()\nlifecycle.Wait()\ngoto end\nend:\n"},
		"startup return before decl": {"pre": "if x {\nreturn nil\n}\n"},
		"grouped var decl":           {"decl": "var (\ndrainWG sync.WaitGroup\nmu sync.Mutex\n)\n"},
		"labeled var decl":           {"decl": "setup:\nvar drainWG sync.WaitGroup\n"},
		"budget shadowed in block":   {"assign": "if x {\nusageFolderShutdownBudget := time.Hour\n_ = usageFolderShutdownBudget\n}\n" + base["assign"]},
		"budget as range var":        {"assign": "for usageFolderShutdownBudget := range xs {\n_ = usageFolderShutdownBudget\n}\n" + base["assign"]},
		"deferred closure body":      {"launch": "go func() {\ndefer close(done)\ndefer func() { close(done) }()\nusageFolder.Wait(c)\n}()\n"},
		"deferred closure value":     {"launch": "go func() {\ndefer close(done)\ndefer func(f func()) { f() }(func() { close(done) })\nusageFolder.Wait(c)\n}()\n"},
		"deferred factory closure":   {"launch": "go func() {\ndefer close(done)\ndefer func() func() { return func() { close(done) } }()()\nusageFolder.Wait(c)\n}()\n"},
	} {
		if v := shutdownWaitViolations(build(over), "usageFolder"); len(v) != 0 {
			t.Errorf("accepted fixture %q rejected: %v", name, v)
		}
	}
	bad := map[string]string{
		"cancel before receive":   build(map[string]string{"recv": "cancel()\n<-done\n"}),
		"done set to nil":         build(map[string]string{"recv": "done = nil\n<-done\n"}),
		"named result launch":     build(map[string]string{"launch": "go func() (done chan struct{}) {\ndefer close(done)\nusageFolder.Wait(c)\nreturn\n}()\n"}),
		"launch with params":      build(map[string]string{"launch": "go func(done chan struct{}) {\ndefer close(done)\nusageFolder.Wait(c)\n}()\n"}),
		"package level done":      build(map[string]string{"pkg": "var done = make(chan struct{})\n", "ch": ""}),
		"var done after launch":   build(map[string]string{"recv": "var done chan struct{}\n<-done\n"}),
		"done assigned in range":  build(map[string]string{"recv": "for done = range chans {\n}\n<-done\n"}),
		"done address taken":      build(map[string]string{"recv": "rebind(&done)\n<-done\n"}),
		"done parenthesized nil":  build(map[string]string{"recv": "(done) = nil\n<-done\n"}),
		"done parenthesized addr": build(map[string]string{"recv": "rebind(&(done))\n<-done\n"}),
		"ctx parenthesized nil":   build(map[string]string{"ch": base["ch"] + "(c) = nil\n"}),
		"done assigned in go":     build(map[string]string{"launch": "go func() {\ndefer close(done)\nusageFolder.Wait(c)\ndone = nil\n}()\n"}),
		"done address in go":      build(map[string]string{"launch": "go func() {\ndefer close(done)\nusageFolder.Wait(c)\nrebind(&done)\n}()\n"}),
		"done closed early":       build(map[string]string{"recv": "close(done)\n<-done\n"}),
		"done sent on":            build(map[string]string{"recv": "done <- struct{}{}\n<-done\n"}),
		"done sent before launch": build(map[string]string{"ch": "done := make(chan struct{}, 1)\ndone <- struct{}{}\n"}),
		"done closed before go":   build(map[string]string{"ch": base["ch"] + "close(done)\n"}),
		"done rebound before go":  build(map[string]string{"ch": base["ch"] + "done = alreadyClosed\n"}),
		"ctx address taken":       build(map[string]string{"ch": base["ch"] + "rebind(&c)\n"}),
		"ctx assigned in range":   build(map[string]string{"ch": base["ch"] + "for c = range xs {\n}\n"}),
		"goto over receive":       build(map[string]string{"recv": "goto cleanup\n<-done\n", "tail": "cleanup:\ncancel()\nlifecycle.Wait()\n"}),
		"goto over lifecycle":     build(map[string]string{"tail": "goto cleanup\ncancel()\nlifecycle.Wait()\ncleanup:\n"}),
		"goto over launch":        build(map[string]string{"ch": base["ch"] + "goto cleanup\n", "recv": "<-done\ncleanup:\n"}),
		"unlaunched closure":      build(map[string]string{"launch": "func() {\ndefer close(done)\nusageFolder.Wait(c)\n}()\n"}),
		"uninvoked closure":       build(map[string]string{"launch": "_ = func() {\ndefer close(done)\nusageFolder.Wait(c)\n}\n"}),
		"ctx rebound in run":      build(map[string]string{"ch": base["ch"] + "c = context.Background()\n"}),
		"ctx redeclared in go":    build(map[string]string{"launch": "go func() {\ndefer close(done)\nvar c = context.Background()\nusageFolder.Wait(c)\n}()\n"}),
		"wait in inner closure":   build(map[string]string{"launch": "go func() {\ndefer close(done)\nfunc() { usageFolder.Wait(c) }()\n}()\n"}),
		"wait in if body":         build(map[string]string{"launch": "go func() {\ndefer close(done)\nif x {\nusageFolder.Wait(c)\n}\n}()\n"}),
		"early return before":     build(map[string]string{"launch": "go func() {\ndefer close(done)\nif x {\nreturn\n}\nusageFolder.Wait(c)\n}()\n"}),
		"wait before drainWG":     build(map[string]string{"drain": "", "assign": base["assign"] + base["ch"] + base["launch"] + base["recv"] + "drainWG.Wait()\n", "ch": "", "launch": "", "recv": ""}),
		"ctx not from timeout":    build(map[string]string{"launch": "go func() {\ndefer close(done)\nif err := usageFolder.Wait(context.Background()); err != nil {\n}\n}()\n"}),
		"ctx bound to wrong budg": build(map[string]string{"assign": "c, cancel := context.WithTimeout(context.Background(), time.Hour)\n"}),
		"receive on other chan":   build(map[string]string{"recv": "<-other\n"}),
		"defer close other":       build(map[string]string{"launch": "go func() {\ndefer close(other)\nusageFolder.Wait(c)\n}()\n"}),
		"wait with other ctx":     build(map[string]string{"launch": "go func() {\ndefer close(done)\nif err := usageFolder.Wait(c2); err != nil {\n}\n}()\n"}),
		"top-level return":        build(map[string]string{"recv": "if x {\nreturn nil\n}\n<-done\n"}),
		"unconditional return":    build(map[string]string{"recv": "<-done\nreturn nil\n"}),
		"no receive":              build(map[string]string{"recv": ""}),
		"no lifecycle wait":       build(map[string]string{"tail": "cancel()\n"}),
		"backward goto":           build(map[string]string{"ch": base["ch"] + "again:\nlog()\n", "recv": "<-done\ngoto again\n"}),
		"return in drain setup":   build(map[string]string{"drain": "if x {\nreturn nil\n}\ndrainWG.Wait()\n"}),
		"budget shadowed define":  build(map[string]string{"assign": "usageFolderShutdownBudget := time.Hour\n" + base["assign"]}),
		"budget shadowed const":   build(map[string]string{"assign": "const usageFolderShutdownBudget = time.Hour\n" + base["assign"]}),
		"budget as run param":     "package main\nfunc run(usageFolderShutdownBudget time.Duration) error {\nvar drainWG sync.WaitGroup\ndrainWG.Wait()\nc, cancel := context.WithTimeout(context.Background(), usageFolderShutdownBudget)\ndone := make(chan struct{})\ngo func() {\ndefer close(done)\nusageFolder.Wait(c)\n}()\n<-done\ncancel()\nlifecycle.Wait()\nreturn nil\n}\n",
		"defer registers close":   build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer sink(func() int { close(done); return 0 }())\nusageFolder.Wait(c)\n}()\n"}),
		"defer registers late":    build(map[string]string{"launch": "go func() {\ndefer close(done)\nusageFolder.Wait(c)\ndefer sink(func() int { close(done); return 0 }())\n}()\n"}),
		"defer returned closure":  build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer sink(func() func() int { return func() int { close(done); return 0 } }()())\nusageFolder.Wait(c)\n}()\n"}),
		"defer factory named res": build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer func() (f func()) { defer func() { f() }(); return func() { close(done) } }()()\nusageFolder.Wait(c)\n}()\n"}),
		"defer factory closes":    build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer func() func() { close(done); return func() {} }()()\nusageFolder.Wait(c)\n}()\n"}),
		"no drainWG decl":         build(map[string]string{"decl": ""}),
		"budget as named result":  "package main\nfunc run() (usageFolderShutdownBudget time.Duration) {\nvar drainWG sync.WaitGroup\ndrainWG.Wait()\nc, cancel := context.WithTimeout(context.Background(), usageFolderShutdownBudget)\ndone := make(chan struct{})\ngo func() {\ndefer close(done)\nusageFolder.Wait(c)\n}()\n<-done\ncancel()\nlifecycle.Wait()\nreturn\n}\n",
		"defer registers send":    build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer sink(func() int { done <- struct{}{}; return 0 }())\nusageFolder.Wait(c)\n}()\n"}),
		// Conservative rejections recorded as limits in the shutdownWaitViolations comment.
		"limit same-named param": build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer sink(func(done chan struct{}) int { close(done); return 0 }(make(chan struct{})))\nusageFolder.Wait(c)\n}()\n"}),
		"limit indirect factory": build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer func() func() { f := func() { close(done) }; return f }()()\nusageFolder.Wait(c)\n}()\n"}),
		"limit arg factory":      build(map[string]string{"launch": "go func() {\ndefer close(done)\ndefer func(f func()) { f() }(func() func() { return func() { close(done) } }())\nusageFolder.Wait(c)\n}()\n"}),
		"wait in other function": "package main\nfunc other() {\ndrainWG.Wait()\nc, cancel := context.WithTimeout(context.Background(), usageFolderShutdownBudget)\ndone := make(chan struct{})\ngo func() {\ndefer close(done)\nusageFolder.Wait(c)\n}()\n<-done\ncancel()\nlifecycle.Wait()\n}\nfunc run() error { return nil }\n",
	}
	// The reason each fixture must be rejected for, so none passes by tripping an earlier check.
	want := map[string]string{
		"cancel before receive":   "cancel cancel is referenced before the folder receive",
		"done set to nil":         "channel done is reassigned between its make and the receive",
		"named result launch":     "launched func literal must have no parameters or results",
		"launch with params":      "launched func literal must have no parameters or results",
		"package level done":      "channel done is not defined by a top-level `done := make(chan ...)`",
		"var done after launch":   "channel done is redeclared between its make and the receive",
		"done assigned in range":  "channel done is reassigned between its make and the receive",
		"done address taken":      "channel done is reassigned between its make and the receive",
		"done parenthesized nil":  "channel done is reassigned between its make and the receive",
		"done parenthesized addr": "channel done is reassigned between its make and the receive",
		"ctx parenthesized nil":   "the WithTimeout ctx c is reassigned before the folder Wait",
		"done assigned in go":     "channel done is reassigned between its make and the receive",
		"done address in go":      "channel done is reassigned between its make and the receive",
		"done closed early":       "channel done is closed or sent on between its make and the receive",
		"done sent on":            "channel done is closed or sent on between its make and the receive",
		"done sent before launch": "channel done is closed or sent on between its make and the receive",
		"done closed before go":   "channel done is closed or sent on between its make and the receive",
		"done rebound before go":  "channel done is reassigned between its make and the receive",
		"ctx address taken":       "ctx c is reassigned before the folder Wait",
		"ctx assigned in range":   "ctx c is reassigned before the folder Wait",
		"goto over receive":       "goto cleanup jumps over a required statement",
		"goto over lifecycle":     "goto cleanup jumps over a required statement",
		"goto over launch":        "goto cleanup jumps over a required statement",
		"unlaunched closure":      "no launched",
		"uninvoked closure":       "no launched",
		"ctx rebound in run":      "is reassigned before the folder Wait",
		"ctx redeclared in go":    "not the folder Wait",
		"wait in inner closure":   "not the folder Wait",
		"wait in if body":         "not the folder Wait",
		"early return before":     "not the folder Wait",
		"wait before drainWG":     "no `ctx, cancel := context.WithTimeout",
		"ctx not from timeout":    "ctx is not the WithTimeout ctx c",
		"ctx bound to wrong budg": "no `ctx, cancel := context.WithTimeout",
		"receive on other chan":   "no top-level receive `<-done`",
		"defer close other":       "no top-level receive `<-other`",
		"wait with other ctx":     "ctx is not the WithTimeout ctx c",
		"top-level return":        "a return between",
		"unconditional return":    "a return between",
		"no receive":              "no top-level receive",
		"no lifecycle wait":       "lifecycle.Wait() not found",
		"wait in other function":  "drainWG.Wait() not found",
		"backward goto":           "goto again jumps backward over a required statement",
		"return in drain setup":   "a return between `var drainWG sync.WaitGroup`",
		"budget shadowed define":  "shadows the package budget",
		"budget shadowed const":   "shadows the package budget",
		"budget as run param":     "shadows the package budget",
		"defer registers close":   "closes or sends on done while registering a defer",
		"defer registers late":    "closes or sends on done while registering a defer",
		"defer returned closure":  "closes or sends on done while registering a defer",
		"defer factory closes":    "closes or sends on done while registering a defer",
		"defer factory named res": "closes or sends on done while registering a defer",
		"no drainWG decl":         "`var drainWG sync.WaitGroup` not found",
		"budget as named result":  "shadows the package budget",
		"defer registers send":    "closes or sends on done while registering a defer",
		"limit same-named param":  "closes or sends on done while registering a defer",
		"limit indirect factory":  "closes or sends on done while registering a defer",
		"limit arg factory":       "closes or sends on done while registering a defer",
	}
	for name, src := range bad {
		got := strings.Join(shutdownWaitViolations(src, "usageFolder"), "; ")
		if got == "" {
			t.Errorf("fixture %q accepted, want rejected", name)
		} else if !strings.Contains(got, want[name]) {
			t.Errorf("fixture %q rejected for the wrong reason: %q, want it to mention %q", name, got, want[name])
		}
	}
}

// checkSweepPassesFlow pins how the sweepPasses slice reaches sweeper.New, inside the function that
// builds it: the literal flows only into the single wireAnalyticsPrecompute call (as its last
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
	if len(wireAssign.Lhs) < 1 || len(wire.Args) != 5 || len(newCall.Args) < 1 || !newCall.Ellipsis.IsValid() {
		t.Fatalf("unexpected call shapes: wire lhs=%d args=%d, sweeper.New args=%d ellipsis=%v", len(wireAssign.Lhs), len(wire.Args), len(newCall.Args), newCall.Ellipsis.IsValid())
	}
	lhs0, ok1 := isSweepPasses(wireAssign.Lhs[0])
	argLast, ok2 := isSweepPasses(wire.Args[4])
	spread, ok3 := isSweepPasses(newCall.Args[len(newCall.Args)-1])
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("wireAnalyticsPrecompute must be called as `sweepPasses, x = wireAnalyticsPrecompute(..., sweepPasses)` and sweeper.New must spread sweepPasses (first result ident=%v, last arg ident=%v, spread ident=%v)", ok1, ok2, ok3)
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
	allowed := map[*ast.Ident]bool{lhs0: true, argLast: true, spread: true}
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
	got, sched := wireAnalyticsPrecompute(ctx, nil, 4*time.Hour, 0, in)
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
