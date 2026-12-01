package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"testing"
)

// main.go is not unit-testable end to end, so this pins from its source how run() wires the Slack
// App Home (PRD #4848), the way TestMainWiresAnalyticsPrecomputeAndWait pins the analytics
// precompute. Deleting any one of these lines, or handing a seam a second value, still compiles and
// still passes every other test in this package, which is why they are pinned here:
//
//   - one budget: the poster spends the *SlackBudget the publisher reads without consuming, so both
//     hold the one value built once;
//   - the publisher is built from that poster, the Home source that SetHandler later binds, the
//     settings cache's public base URL and the delivery verifier's Reset, and the event handlers
//     carry it as Home beside the replier;
//   - the linker's and the handler's link-change hooks both call the publisher;
//   - the publisher's goroutine, and the first request the server accepts, come after the source has
//     its run reader and the handler its hook.
//
// The checks read the syntax tree, so formatting does not matter; they require each statement to be
// a direct statement of the function that builds slackBudget (not inside a branch).

// slackHomeMain is main.go parsed, with the statement list of the function that wires Slack.
type slackHomeMain struct {
	t    *testing.T
	file *ast.File
	body []ast.Stmt
}

func exprStr(e ast.Expr) string {
	if e == nil {
		return "<missing>"
	}
	return types.ExprString(e)
}

func parseSlackHomeMain(t *testing.T) *slackHomeMain {
	t.Helper()
	if _, err := os.Stat("main.go"); err != nil {
		t.Fatal(err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	m := &slackHomeMain{t: t, file: file}
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		for _, st := range fd.Body.List {
			if a, ok := st.(*ast.AssignStmt); ok && a.Tok == token.DEFINE && exprStr(a.Lhs[0]) == "slackBudget" {
				m.body = fd.Body.List
			}
		}
	}
	if m.body == nil {
		t.Fatal("main.go has no top-level `slackBudget := ...` statement in a function body")
	}
	return m
}

// calls is every call in main.go whose callee reads fn.
func (m *slackHomeMain) calls(fn string) []*ast.CallExpr {
	var out []*ast.CallExpr
	ast.Inspect(m.file, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && exprStr(c.Fun) == fn {
			out = append(out, c)
		}
		return true
	})
	return out
}

// writes counts the assignments and declarations of name anywhere in main.go: a second one is a
// shadowing or a later write, so a seam would get a different value than the one pinned here.
func (m *slackHomeMain) writes(name string) int {
	n := 0
	ast.Inspect(m.file, func(node ast.Node) bool {
		switch s := node.(type) {
		case *ast.AssignStmt:
			for _, l := range s.Lhs {
				if exprStr(l) == name {
					n++
				}
			}
		case *ast.ValueSpec:
			for _, id := range s.Names {
				if id.Name == name {
					n++
				}
			}
		}
		return true
	})
	return n
}

// define is the one top-level `name := call` (or `name, err := call`) and its call.
func (m *slackHomeMain) define(name string) (token.Pos, *ast.CallExpr) {
	m.t.Helper()
	var at token.Pos
	var call *ast.CallExpr
	found := 0
	for _, st := range m.body {
		a, ok := st.(*ast.AssignStmt)
		if !ok || a.Tok != token.DEFINE || len(a.Rhs) != 1 || exprStr(a.Lhs[0]) != name {
			continue
		}
		if c, ok := a.Rhs[0].(*ast.CallExpr); ok {
			at, call = a.Pos(), c
			found++
		}
	}
	if found != 1 {
		m.t.Errorf("main.go has %d top-level `%s := <call>` statements, want exactly 1", found, name)
		return token.NoPos, &ast.CallExpr{Fun: ast.NewIdent("<missing>")}
	}
	return at, call
}

// stmt is the position of the one top-level call statement that reads want.
func (m *slackHomeMain) stmt(want string) token.Pos {
	m.t.Helper()
	var at token.Pos
	found := 0
	for _, st := range m.body {
		if e, ok := st.(*ast.ExprStmt); ok && exprStr(e.X) == want {
			at = e.Pos()
			found++
		}
	}
	if found != 1 {
		m.t.Errorf("main.go has %d top-level `%s` statements, want exactly 1", found, want)
		return token.NoPos
	}
	return at
}

// goStmt is the position of the one top-level `go func() { ... }()` whose body holds the statement
// that reads want directly.
func (m *slackHomeMain) goStmt(want string) token.Pos {
	m.t.Helper()
	var at token.Pos
	found := 0
	for _, st := range m.body {
		g, ok := st.(*ast.GoStmt)
		if !ok {
			continue
		}
		lit, ok := g.Call.Fun.(*ast.FuncLit)
		if !ok {
			continue
		}
		for _, inner := range lit.Body.List {
			if e, ok := inner.(*ast.ExprStmt); ok && exprStr(e.X) == want {
				at = g.Pos()
				found++
			}
		}
	}
	if found != 1 {
		m.t.Errorf("main.go has %d top-level `go func() { ... %s ... }()` statements, want exactly 1", found, want)
		return token.NoPos
	}
	return at
}

// litArg is argument idx of call, which must be a call of fn with a composite literal of type typ there.
func (m *slackHomeMain) litArg(call *ast.CallExpr, fn string, idx int, typ string) *ast.CompositeLit {
	m.t.Helper()
	if exprStr(call.Fun) != fn || len(call.Args) <= idx {
		m.t.Errorf("want a call of %s with at least %d arguments, got %s", fn, idx+1, exprStr(call.Fun))
		return nil
	}
	lit, ok := call.Args[idx].(*ast.CompositeLit)
	if !ok || exprStr(lit.Type) != typ {
		m.t.Errorf("argument %d of %s is %s, want a %s literal", idx, fn, exprStr(call.Args[idx]), typ)
		return nil
	}
	return lit
}

// fieldStr is the source text of the value of key in lit ("<missing>" when it has none).
func fieldStr(lit *ast.CompositeLit, key string) string {
	if lit != nil {
		for _, el := range lit.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok && exprStr(kv.Key) == key {
				return exprStr(kv.Value)
			}
		}
	}
	return "<missing>"
}

func (m *slackHomeMain) wantFields(what string, lit *ast.CompositeLit, want [][2]string) {
	m.t.Helper()
	if lit == nil {
		return
	}
	for _, kv := range want {
		if got := fieldStr(lit, kv[0]); got != kv[1] {
			m.t.Errorf("%s: %s is %s, want %s", what, kv[0], got, kv[1])
		}
	}
}

func TestMainWiresSlackHome(t *testing.T) {
	m := parseSlackHomeMain(t)

	// Each of these names is written once: a shadowing or a later write would hand a seam another value.
	for _, name := range []string{"slackBudget", "slackPoster", "slackHomeSrc", "slackHome"} {
		if n := m.writes(name); n != 1 {
			t.Errorf("%s is assigned or declared %d times in main.go, want once", name, n)
		}
	}

	// One budget, built once, and the poster built with it.
	if n := len(m.calls("slacksvc.NewSlackBudget")); n != 1 {
		t.Errorf("main.go calls slacksvc.NewSlackBudget %d times, want once: the poster and the publisher must share one budget", n)
	}
	if _, c := m.define("slackBudget"); exprStr(c) != "slacksvc.NewSlackBudget()" {
		t.Errorf("slackBudget is %s, want slacksvc.NewSlackBudget()", exprStr(c))
	}
	_, poster := m.define("slackPoster")
	if exprStr(poster.Fun) != "slacksvc.NewPoster" || len(poster.Args) != 3 || exprStr(poster.Args[2]) != "slackBudget" {
		t.Errorf("slackPoster is %s, want slacksvc.NewPoster(..., slackBudget)", exprStr(poster))
	}

	// The publisher: from that poster and budget, and the source SetHandler binds below. It reads the
	// public base URL from the settings cache, and resets the delivery verifier's Slack-id-keyed DM
	// cache when the bot token switches installations (its only reset, so dropping it goes unseen).
	pubAt, pub := m.define("slackHome")
	m.wantFields("slacksvc.NewHomePublisher config", m.litArg(pub, "slacksvc.NewHomePublisher", 0, "slacksvc.HomePublisherConfig"),
		[][2]string{
			{"Poster", "slackPoster"}, {"Budget", "slackBudget"}, {"Source", "slackHomeSrc"},
			{"BaseURL", "settingsCache.PublicBaseURL"}, {"ResetDelivery", "slackDelivery.Reset"},
		})
	if _, src := m.define("slackHomeSrc"); exprStr(src.Fun) != "newSlackHomeSource" {
		t.Errorf("slackHomeSrc is %s, want newSlackHomeSource(...)", exprStr(src))
	}

	// The event handlers carry the publisher as Home beside the replier, and the manager is built
	// from them after the publisher exists (it captures its handlers at construction).
	mgrAt, mgr := m.define("slackManager")
	cfg := m.litArg(mgr, "slacksvc.NewManager", 1, "slacksvc.Config")
	if cfg != nil {
		var handlers *ast.CompositeLit
		for _, el := range cfg.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok && exprStr(kv.Key) == "Messages" {
				handlers, _ = kv.Value.(*ast.CompositeLit)
			}
		}
		if handlers == nil || exprStr(handlers.Type) != "slacksvc.EventHandlers" {
			t.Errorf("the manager config's Messages is %s, want a slacksvc.EventHandlers literal", fieldStr(cfg, "Messages"))
		}
		m.wantFields("the manager's event handlers", handlers, [][2]string{{"Messages", "slackReplier"}, {"Home", "slackHome"}})
	}

	// Both link-change hooks, the source's reader and the publisher's goroutine.
	m.stmt("slackLinker.SetOnLinkChanged(slackHome.LinkChanged)")
	setHandler := m.stmt("slackHomeSrc.SetHandler(h)")
	setHook := m.stmt("h.SetSlackLinkChangedHook(slackHome.LinkChanged)")
	run := m.goStmt("slackHome.Run(ctx)")

	// The HTTP listeners are bound once, and only after the hooks above are set.
	var bindAt token.Pos
	if binds := m.calls("bindWorkerListeners"); len(binds) != 1 {
		t.Errorf("main.go calls bindWorkerListeners %d times, want once", len(binds))
	} else {
		bindAt = binds[0].Pos()
	}

	before := func(a, b token.Pos, why string) {
		t.Helper()
		if a != token.NoPos && b != token.NoPos && a >= b {
			t.Errorf("%s", why)
		}
	}
	before(pubAt, mgrAt, "slacksvc.NewHomePublisher must be built before slacksvc.NewManager: the manager captures its event handlers at construction")
	before(setHandler, run, "slackHomeSrc.SetHandler(h) must run before the publisher's goroutine starts: its first Home read would find no run reader")
	before(setHook, run, "h.SetSlackLinkChangedHook must run before the publisher's goroutine starts")
	before(setHandler, bindAt, "slackHomeSrc.SetHandler(h) must run before the HTTP listeners bind")
	before(setHook, bindAt, "h.SetSlackLinkChangedHook must run before the HTTP listeners bind: a link change before it would never reach the publisher")
}
