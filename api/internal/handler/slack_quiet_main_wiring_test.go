package handler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// wiringCall returns the call expression e is, or nil.
func wiringCall(e ast.Expr) *ast.CallExpr {
	c, _ := e.(*ast.CallExpr)
	return c
}

// wiringIsPkgCall reports whether c is pkg.name(...).
func wiringIsPkgCall(c *ast.CallExpr, pkg, name string) bool {
	if c == nil {
		return false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}

// TestMainWiresTheQuietHoursSchedulerAndZoneRefresher pins two lines of cmd/server/main.go that no
// other test can see (main is not unit-testable end to end): the production notifier is given a
// boot id (without one its scheduler stays off, so no quiet-hours summary, decision re-post or
// retry ever runs, and nothing else would notice), and the handler's prefs save is given the
// notifier's zone fetch, bound to that same notifier and built after the handler.
func TestMainWiresTheQuietHoursSchedulerAndZoneRefresher(t *testing.T) {
	const mainGo = "../../cmd/server/main.go"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, mainGo, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", mainGo, err)
	}

	var (
		notifierVar, handlerVar string
		notifierCall            *ast.CallExpr
		handlerPos              token.Pos
		refresher               *ast.CallExpr
	)
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) != 1 || len(x.Rhs) != 1 {
				return true
			}
			id, ok := x.Lhs[0].(*ast.Ident)
			if !ok {
				return true
			}
			switch c := wiringCall(x.Rhs[0]); {
			case wiringIsPkgCall(c, "slacksvc", "NewNotifier"):
				notifierVar, notifierCall = id.Name, c
			case wiringIsPkgCall(c, "handler", "New"):
				handlerVar, handlerPos = id.Name, x.Pos()
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SetSlackTZRefresher" {
				refresher = x
			}
		}
		return true
	})

	if notifierCall == nil {
		t.Fatal("main.go does not build the Slack notifier with slacksvc.NewNotifier")
	}
	var boot *ast.CallExpr
	for _, a := range notifierCall.Args {
		if c := wiringCall(a); wiringIsPkgCall(c, "slacksvc", "WithBootID") {
			boot = c
		}
	}
	if boot == nil {
		t.Fatal("the production notifier is built without slacksvc.WithBootID: its scheduler would stay off")
	}
	if len(boot.Args) != 1 || !wiringIsPkgCall(wiringCall(boot.Args[0]), "uuid", "New") {
		t.Fatal("slacksvc.WithBootID must be given a fresh uuid.New() per process start")
	}

	if refresher == nil {
		t.Fatal("main.go never calls SetSlackTZRefresher: a prefs save would not fetch the owner's Slack zone")
	}
	if sel := refresher.Fun.(*ast.SelectorExpr); handlerVar == "" || !wiringIsIdent(sel.X, handlerVar) {
		t.Fatalf("SetSlackTZRefresher must be called on the handler built by handler.New (%q)", handlerVar)
	}
	if refresher.Pos() < handlerPos {
		t.Fatal("SetSlackTZRefresher is called before the handler is built")
	}
	if len(refresher.Args) != 1 {
		t.Fatalf("SetSlackTZRefresher takes one function, got %d arguments", len(refresher.Args))
	}
	fn, ok := refresher.Args[0].(*ast.FuncLit)
	if !ok || len(fn.Body.List) != 1 {
		t.Fatal("the zone refresher must be a function literal that only returns the notifier's fetch")
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		t.Fatal("the zone refresher must return the notifier's fetch")
	}
	call := wiringCall(ret.Results[0])
	if call == nil || len(call.Args) != 3 {
		t.Fatal("the zone refresher must call RefreshUserTZ(ctx, userID, false)")
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "RefreshUserTZ" || !wiringIsIdent(sel.X, notifierVar) {
		t.Fatalf("the zone refresher must call RefreshUserTZ on the production notifier (%q)", notifierVar)
	}
	if !wiringIsIdent(call.Args[2], "false") {
		t.Fatal("the prefs-save zone fetch must not force a fetch: RefreshUserTZ(ctx, userID, false)")
	}
}

func wiringIsIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
