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

// TestMainWiresTheQuietHoursSchedulerAndZoneRefresher pins the lines of cmd/server/main.go that no
// other test can see (main is not unit-testable end to end): the production notifier is given a
// boot id (without one its scheduler stays off, so no quiet-hours summary, decision re-post or
// retry ever runs, and nothing else would notice), the App Home source as its digest source
// (without one no daily digest is ever selected), and the handler's prefs save is given the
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
		homeSrcVar              string
		homeSrcPos              token.Pos
	)
	// Only direct statements of run() count: a call nested in a branch, loop or closure may never
	// execute at startup, so it does not prove the wiring.
	var runBody *ast.BlockStmt
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "run" && fd.Body != nil {
			runBody = fd.Body
		}
	}
	if runBody == nil {
		t.Fatal("main.go has no run() function to hold the startup wiring")
	}
	for _, stmt := range runBody.List {
		switch x := stmt.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) != 1 || len(x.Rhs) != 1 {
				continue
			}
			id, ok := x.Lhs[0].(*ast.Ident)
			if !ok {
				continue
			}
			switch c := wiringCall(x.Rhs[0]); {
			case wiringIsPkgCall(c, "slacksvc", "NewNotifier"):
				notifierVar, notifierCall = id.Name, c
			case wiringIsPkgCall(c, "handler", "New"):
				handlerVar, handlerPos = id.Name, x.Pos()
			case c != nil && wiringIsIdent(c.Fun, "newSlackHomeSource"):
				homeSrcVar, homeSrcPos = id.Name, x.Pos()
			}
		case *ast.ExprStmt:
			if c := wiringCall(x.X); c != nil {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SetSlackTZRefresher" {
					refresher = c
				}
			}
		}
	}

	if notifierCall == nil {
		t.Fatal("run() does not build the Slack notifier with slacksvc.NewNotifier as a top-level statement")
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

	// The daily digest (PRD #4850 M2): the scheduler selects no digest without a source, and nothing
	// else would notice. The source is the App Home's (one reader over the open decisions and usage),
	// built before the notifier.
	var digest *ast.CallExpr
	for _, a := range notifierCall.Args {
		if c := wiringCall(a); wiringIsPkgCall(c, "slacksvc", "WithDigestSource") {
			digest = c
		}
	}
	if digest == nil {
		t.Fatal("the production notifier is built without slacksvc.WithDigestSource: no daily digest would ever be selected")
	}
	if homeSrcVar == "" || len(digest.Args) != 1 || !wiringIsIdent(digest.Args[0], homeSrcVar) {
		t.Fatalf("slacksvc.WithDigestSource must be given the App Home source built by newSlackHomeSource (%q)", homeSrcVar)
	}
	if homeSrcPos > notifierCall.Pos() {
		t.Fatal("the Home source is built after the notifier that reads through it")
	}

	// Issue #4952: the live card's Show run details preference is read through WithCardDetails,
	// given the same store as WithNotifyPrefs. Without it every owner's active card is compact.
	var prefsArg, detailsArg ast.Expr
	for _, a := range notifierCall.Args {
		c := wiringCall(a)
		switch {
		case wiringIsPkgCall(c, "slacksvc", "WithNotifyPrefs") && len(c.Args) == 1:
			prefsArg = c.Args[0]
		case wiringIsPkgCall(c, "slacksvc", "WithCardDetails") && len(c.Args) == 1:
			detailsArg = c.Args[0]
		}
	}
	if detailsArg == nil {
		t.Fatal("the production notifier is built without slacksvc.WithCardDetails: opted-in owners would get compact cards")
	}
	if id, ok := prefsArg.(*ast.Ident); !ok || !wiringIsIdent(detailsArg, id.Name) {
		t.Fatal("slacksvc.WithCardDetails must be given the same store as slacksvc.WithNotifyPrefs")
	}

	if refresher == nil {
		t.Fatal("run() never calls SetSlackTZRefresher as a top-level statement: a prefs save would not fetch the owner's Slack zone")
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
	// The hook is cmd/server's slackTZRefresher (unit-tested there: it fetches only while Slack is
	// enabled, unforced, with the handler's bounded context and the saving owner), given the settings
	// cache's enabled check and the production notifier's fetch.
	gate := wiringCall(refresher.Args[0])
	if gate == nil || !wiringIsIdent(gate.Fun, "slackTZRefresher") || len(gate.Args) != 2 {
		t.Fatal("the zone refresher must be slackTZRefresher(settingsCache.SlackEnabled, <notifier>.RefreshUserTZ)")
	}
	if sel, ok := gate.Args[0].(*ast.SelectorExpr); !ok || sel.Sel.Name != "SlackEnabled" || !wiringIsIdent(sel.X, "settingsCache") {
		t.Fatal("the zone refresher must be gated on settingsCache.SlackEnabled: a disabled integration must not call Slack")
	}
	if sel, ok := gate.Args[1].(*ast.SelectorExpr); !ok || sel.Sel.Name != "RefreshUserTZ" || !wiringIsIdent(sel.X, notifierVar) {
		t.Fatalf("the zone refresher must call RefreshUserTZ on the production notifier (%q)", notifierVar)
	}
}

func wiringIsIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
