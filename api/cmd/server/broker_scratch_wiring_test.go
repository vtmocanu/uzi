package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// main.go is not unit-testable end to end, so this pins the broker scratch wiring from source, as
// TestMainWiresUsageFolderPassAndWait does for the usage folder: run calls configureBrokerScratch
// exactly once, as a top-level statement before every workersvc.New, refuses boot when it fails
// (the next statement is `if <err> != nil { return ... }` on that call's error) and defers the Close
// of the scratch it returns. Without the call, production would silently publish on the broker's
// unconfigured per-process temporary directory, which has no crash reclaim and no lock; without
// the refusal it would go on with a nil scratch, whose deferred Close then dereferences nil.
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
// `<scratch>, <err> := configureBrokerScratch(...)` statement, a workersvc.New (or none) that does
// not follow it, a statement right after it that is not `if <err> != nil { ...; return <not the
// literal nil> }` on that statement's own error variable, and no top-level defer after it that calls
// <scratch>.Close.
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
	var scratchVar, errVar string
	configureIdx := -1
	for i, st := range run.Body.List {
		as, ok := st.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 2 || len(as.Rhs) != 1 || as.Rhs[0] != ast.Expr(configureCalls[0]) {
			continue
		}
		if id, ok := as.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
			scratchVar, configureIdx = id.Name, i
			errVar = ""
			if e, ok := as.Lhs[1].(*ast.Ident); ok && e.Name != "_" {
				errVar = e.Name
			}
		}
	}
	if configureIdx < 0 {
		return []string{"run: configureBrokerScratch must be the right-hand side of a top-level `<scratch>, <err> := configureBrokerScratch(...)` statement"}
	}

	var out []string

	// A boot that fails must refuse to start: the statement right after the call returns on its own
	// error. A log line there would carry on with a nil scratch, and the deferred Close below would
	// then dereference it.
	switch {
	case errVar == "":
		out = append(out, "run: the error configureBrokerScratch returns is discarded; it must be bound to a name and checked")
	case configureIdx+1 >= len(run.Body.List) || !refusesBootOnError(run.Body.List[configureIdx+1], errVar):
		out = append(out, "run: the statement right after configureBrokerScratch must be `if "+errVar+" != nil { ...; return <not the literal nil> }`: a failed scratch boot must refuse to start")
	}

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

// refusesBootOnError reports whether st is `if <errVar> != nil { ...; return <not the literal nil> }`:
// no init statement, no else, the condition on errVar itself and a body that ends in a return with
// at least one result that is not the literal nil. The check asks only that the result is not the
// literal nil; it does not require errVar to appear in it, so a fresh `errors.New(...)` passes.
// A bare return cannot occur in run (it returns an error, so it does not compile); this refuses it
// anyway, as it refuses a return of only nil, which would make run return a nil error: the process
// would exit 0 without ever starting.
func refusesBootOnError(st ast.Stmt, errVar string) bool {
	ifs, ok := st.(*ast.IfStmt)
	if !ok || ifs.Init != nil || ifs.Else != nil || len(ifs.Body.List) == 0 {
		return false
	}
	is := func(e ast.Expr, name string) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		return ok && id.Name == name
	}
	errAgainstNil := func(a, b ast.Expr) bool { return is(a, errVar) && is(b, "nil") }
	cond, ok := ast.Unparen(ifs.Cond).(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ || (!errAgainstNil(cond.X, cond.Y) && !errAgainstNil(cond.Y, cond.X)) {
		return false
	}
	ret, ok := ifs.Body.List[len(ifs.Body.List)-1].(*ast.ReturnStmt)
	if !ok {
		return false
	}
	for _, r := range ret.Results {
		if !is(r, "nil") {
			return true
		}
	}
	return false
}

func TestBrokerScratchWiringViolationsFixtures(t *testing.T) {
	base := map[string]string{
		"pre":       "cfg, err := load()\nif err != nil {\nreturn err\n}\n",
		"configure": "brokerScratch, err := configureBrokerScratch(cfg)\n",
		"check":     "if err != nil {\nreturn err\n}\n",
		"defer":     "defer func() {\nif err := brokerScratch.Close(); err != nil {\nlog()\n}\n}()\n",
		"new":       "wsvc := workersvc.New(q, box)\n_ = wsvc\n",
		"tail":      "",
	}
	build := func(over map[string]string) string {
		var b strings.Builder
		b.WriteString("package main\nfunc run() error {\n")
		for _, k := range []string{"pre", "configure", "check", "defer", "new", "tail"} {
			if v, ok := over[k]; ok {
				b.WriteString(v)
			} else {
				b.WriteString(base[k])
			}
		}
		b.WriteString("return nil\n}\n")
		return b.String()
	}
	if v := brokerScratchWiringViolations(build(nil)); len(v) != 0 {
		t.Fatalf("good fixture rejected: %v", v)
	}
	for name, over := range map[string]map[string]string{
		"another error variable":    {"configure": "brokerScratch, scratchErr := configureBrokerScratch(cfg)\n", "check": "if scratchErr != nil {\nreturn scratchErr\n}\n"},
		"wrapped error":             {"check": "if err != nil {\nreturn fmt.Errorf(\"scratch: %w\", err)\n}\n"},
		"a log line before return":  {"check": "if err != nil {\nlog(err)\nreturn err\n}\n"},
		"nil on the left":           {"check": "if nil != err {\nreturn err\n}\n"},
		"a fresh error not wrapped": {"check": "if err != nil {\nreturn errors.New(\"no scratch\")\n}\n"},
	} {
		if v := brokerScratchWiringViolations(build(over)); len(v) != 0 {
			t.Errorf("accepted fixture %q rejected: %v", name, v)
		}
	}
	nothing := map[string]string{"configure": "", "check": "", "defer": ""}
	for name, over := range map[string]map[string]string{
		"deleted call":               nothing,
		"call moved after the build": {"configure": "", "check": "", "defer": "", "new": base["new"] + base["configure"] + base["check"] + base["defer"]},
		"dropped defer":              {"defer": ""},
		"defer closes another var":   {"defer": "defer other.Close()\n"},
		"error logged not returned":  {"check": "if err != nil {\nlog(err)\n}\n"},
		"error ignored":              {"check": ""},
		"error discarded":            {"configure": "brokerScratch, _ := configureBrokerScratch(cfg)\n", "check": ""},
		"returns nil on error":       {"check": "if err != nil {\nreturn nil\n}\n"},
		"bare return on error":       {"check": "if err != nil {\nreturn\n}\n"},
		"return before the log":      {"check": "if err != nil {\nreturn err\nlog(err)\n}\n"},
		"checks another variable":    {"check": "if cfg != nil {\nreturn err\n}\n"},
		"checks equality":            {"check": "if err == nil {\nreturn err\n}\n"},
		"condition on a call":        {"check": "if f(err) != nil {\nreturn err\n}\n"},
		"checks against a sentinel":  {"check": "if err != io.EOF {\nreturn err\n}\n"},
		"else branch":                {"check": "if err != nil {\nreturn err\n} else {\nlog()\n}\n"},
		"init statement":             {"check": "if err := check(); err != nil {\nreturn err\n}\n"},
		"check not right after":      {"check": "log()\n" + base["check"]},
		"empty refusal":              {"check": "if err != nil {\n}\n"},
		"second call":                {"new": base["new"] + "other, err := configureBrokerScratch(cfg)\n_ = other\n"},
		"call in a branch":           {"configure": "var brokerScratch *Scratch\nif cfg.On {\nbrokerScratch, err = configureBrokerScratch(cfg)\n}\n", "check": "if err != nil {\nreturn err\n}\n"},
		"no workersvc.New":           {"new": ""},
	} {
		v := brokerScratchWiringViolations(build(over))
		if len(v) == 0 {
			t.Errorf("fixture %q accepted, want a violation", name)
		}
		// A fixture that does not parse is rejected for the wrong reason, whatever it meant to test.
		for _, msg := range v {
			if strings.HasPrefix(msg, "parse:") {
				t.Errorf("fixture %q does not parse, so its rejection proves nothing: %s", name, msg)
			}
		}
	}
}
