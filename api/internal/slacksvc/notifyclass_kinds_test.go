package slacksvc

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Exhaustiveness guard of the notification kinds (PRD #4849). It parses every non-test Go file
// in the api module and collects the Kind of each notifysvc.Notification composite literal
// (selector form everywhere, and the bare Notification inside package notifysvc). The set it
// finds must equal testdata/notifyclass_kinds.txt, so a producer that adds, renames or drops a
// kind fails here until the fixture, the audit table in the PRD and notifyKindClasses below are
// updated together.
//
// Kind expressions are resolved, never skipped: a string literal, a constant (package-level,
// package-qualified through the file's imports, or declared inside the enclosing function, such
// as schedsvc's `const kind, title = ...`), or a concatenation of those. An expression the
// scanner cannot resolve, and a Notification literal with no Kind key, fail the test with
// file:line. A Notification built field by field (n.Kind = ...) is not seen; no producer does
// that today.

// kindsFixture is the audited kind set, one kind per line.
const kindsFixture = "testdata/notifyclass_kinds.txt"

// notifyKindClasses states the audited class of every kind in the fixture. The automation kinds
// are the five automation producers; every other kind is deliberately account (always posted),
// listed explicitly so that a kind cannot be account merely by being forgotten.
var notifyKindClasses = map[string]notifyClass{
	"schedule_error":             classAutomation,
	"selfimprove_skipped":        classAutomation,
	"ci_autofix_halted":          classAutomation,
	"mr_rework_halted":           classAutomation,
	"judge_review":               classAutomation,
	"vault_locked":               classAccount,
	"early_limit_reset":          classAccount,
	"weekly_limit_warning":       classAccount,
	"guardrail_override_decided": classAccount,
	"guard_role_excluded":        classAccount,
	"custody_episode":            classAccount,
	"health_episode":             classAccount,
}

type kindsConst struct {
	expr ast.Expr
	file *kindsFile
}

type kindsFile struct {
	path    string // module-relative, slash-separated
	dir     string // module-relative package directory
	imports map[string]string
	ast     *ast.File
}

type kindsScanner struct {
	fset       *token.FileSet
	modulePath string
	files      []*kindsFile
	consts     map[string]map[string]kindsConst // package dir -> const name -> definition
}

// moduleRoot walks up from the working directory to the directory holding go.mod.
func moduleRoot(t *testing.T) (root, modulePath string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // G304: dir is an ancestor of the test working directory
		if err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
					return dir, strings.TrimSpace(rest)
				}
			}
			t.Fatalf("%s/go.mod has no module line", dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

func newKindsScanner(t *testing.T, root, modulePath string) *kindsScanner {
	t.Helper()
	s := &kindsScanner{fset: token.NewFileSet(), modulePath: modulePath, consts: map[string]map[string]kindsConst{}}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "vendor" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".") && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(s.fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		kf := &kindsFile{path: rel, dir: path.Dir(rel), imports: map[string]string{}, ast: f}
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			name := path.Base(ip)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			kf.imports[name] = ip
		}
		s.files = append(s.files, kf)
		s.collectConsts(kf)
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s: %v", root, err)
	}
	return s
}

// collectConsts records the package-level constants of one file under its package directory.
func (s *kindsScanner) collectConsts(kf *kindsFile) {
	m := s.consts[kf.dir]
	if m == nil {
		m = map[string]kindsConst{}
		s.consts[kf.dir] = m
	}
	for _, d := range kf.ast.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.CONST {
			addConstSpecs(m, gd, kf)
		}
	}
}

// addConstSpecs adds name -> value for each const spec of gd. A spec without its own values
// (an implicit iota repetition) gets a nil expression, which resolves as an error if used.
func addConstSpecs(into map[string]kindsConst, gd *ast.GenDecl, kf *kindsFile) {
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range vs.Names {
			var e ast.Expr
			if len(vs.Values) == len(vs.Names) {
				e = vs.Values[i]
			}
			into[name.Name] = kindsConst{expr: e, file: kf}
		}
	}
}

// localConsts collects every const declared inside decl's function body.
func localConsts(decl ast.Decl, kf *kindsFile) map[string]kindsConst {
	fd, ok := decl.(*ast.FuncDecl)
	if !ok || fd.Body == nil {
		return nil
	}
	locals := map[string]kindsConst{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if ds, ok := n.(*ast.DeclStmt); ok {
			if gd, ok := ds.Decl.(*ast.GenDecl); ok && gd.Tok == token.CONST {
				addConstSpecs(locals, gd, kf)
			}
		}
		return true
	})
	return locals
}

// resolve evaluates a Kind expression to its string value.
func (s *kindsScanner) resolve(e ast.Expr, kf *kindsFile, locals map[string]kindsConst, depth int) (string, error) {
	if depth > 8 {
		return "", fmt.Errorf("constant chain too deep")
	}
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", fmt.Errorf("non-string literal %s", v.Value)
		}
		return strconv.Unquote(v.Value)
	case *ast.ParenExpr:
		return s.resolve(v.X, kf, locals, depth+1)
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", fmt.Errorf("operator %s is not a concatenation", v.Op)
		}
		l, err := s.resolve(v.X, kf, locals, depth+1)
		if err != nil {
			return "", err
		}
		r, err := s.resolve(v.Y, kf, locals, depth+1)
		if err != nil {
			return "", err
		}
		return l + r, nil
	case *ast.Ident:
		if c, ok := locals[v.Name]; ok {
			return s.resolveConst(v.Name, c, depth)
		}
		if c, ok := s.consts[kf.dir][v.Name]; ok {
			return s.resolveConst(v.Name, c, depth)
		}
		return "", fmt.Errorf("identifier %s is not a constant of package %s or of the enclosing function", v.Name, kf.dir)
	case *ast.SelectorExpr:
		x, ok := v.X.(*ast.Ident)
		if !ok {
			return "", fmt.Errorf("selector on a non-identifier")
		}
		ip, ok := kf.imports[x.Name]
		if !ok {
			return "", fmt.Errorf("%s is not an imported package of %s", x.Name, kf.path)
		}
		dir, ok := strings.CutPrefix(ip, s.modulePath+"/")
		if !ok {
			return "", fmt.Errorf("package %s is outside the module", ip)
		}
		c, ok := s.consts[dir][v.Sel.Name]
		if !ok {
			return "", fmt.Errorf("%s.%s is not a constant of %s", x.Name, v.Sel.Name, dir)
		}
		return s.resolveConst(x.Name+"."+v.Sel.Name, c, depth)
	default:
		return "", fmt.Errorf("unsupported expression %T", e)
	}
}

func (s *kindsScanner) resolveConst(name string, c kindsConst, depth int) (string, error) {
	if c.expr == nil {
		return "", fmt.Errorf("constant %s has no explicit value", name)
	}
	return s.resolve(c.expr, c.file, nil, depth+1)
}

// isNotificationType reports whether t names notifysvc.Notification from file kf.
func (s *kindsScanner) isNotificationType(t ast.Expr, kf *kindsFile) bool {
	switch v := t.(type) {
	case *ast.Ident:
		return v.Name == "Notification" && kf.dir == "internal/notifysvc"
	case *ast.SelectorExpr:
		x, ok := v.X.(*ast.Ident)
		return ok && v.Sel.Name == "Notification" && kf.imports[x.Name] == s.modulePath+"/internal/notifysvc"
	}
	return false
}

// scan returns every Kind found, mapped to the positions that publish it, and the problems that
// stop a Notification literal from being accounted for.
func (s *kindsScanner) scan() (kinds map[string][]string, problems []string) {
	kinds = map[string][]string{}
	for _, kf := range s.files {
		for _, decl := range kf.ast.Decls {
			locals := localConsts(decl, kf)
			ast.Inspect(decl, func(n ast.Node) bool {
				cl, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				var lits []*ast.CompositeLit
				switch {
				case cl.Type != nil && s.isNotificationType(cl.Type, kf):
					lits = []*ast.CompositeLit{cl}
				case cl.Type != nil:
					// []notifysvc.Notification{{...}}: the elements carry no type of their own.
					if at, ok := cl.Type.(*ast.ArrayType); ok && s.isNotificationType(at.Elt, kf) {
						for _, el := range cl.Elts {
							if inner, ok := el.(*ast.CompositeLit); ok && inner.Type == nil {
								lits = append(lits, inner)
							}
						}
					}
				}
				for _, lit := range lits {
					s.collect(lit, kf, locals, kinds, &problems)
				}
				return true
			})
		}
	}
	sort.Strings(problems)
	return kinds, problems
}

func (s *kindsScanner) collect(lit *ast.CompositeLit, kf *kindsFile, locals map[string]kindsConst, kinds map[string][]string, problems *[]string) {
	pos := s.fset.Position(lit.Pos())
	where := fmt.Sprintf("%s:%d", kf.path, pos.Line)
	var kindExpr ast.Expr
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			*problems = append(*problems, where+": Notification literal has positional fields; the scanner cannot find its Kind")
			return
		}
		if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Kind" {
			kindExpr = kv.Value
		}
	}
	if kindExpr == nil {
		*problems = append(*problems, where+": Notification literal has no Kind key")
		return
	}
	kp := s.fset.Position(kindExpr.Pos())
	val, err := s.resolve(kindExpr, kf, locals, 0)
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("%s:%d: cannot resolve the Kind expression: %v", kf.path, kp.Line, err))
		return
	}
	kinds[val] = append(kinds[val], fmt.Sprintf("%s:%d", kf.path, kp.Line))
}

func readKindsFixture(t *testing.T) map[string]bool {
	t.Helper()
	f, err := os.Open(kindsFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if out[line] {
			t.Errorf("%s lists %q twice", kindsFixture, line)
		}
		out[line] = true
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestNotifyClassKindsMatchTheFixture(t *testing.T) {
	root, modulePath := moduleRoot(t)
	found, problems := newKindsScanner(t, root, modulePath).scan()
	for _, p := range problems {
		t.Error(p)
	}

	// A scan that found nothing, or lost a producer, must not pass for an empty fixture.
	if _, ok := found["ci_autofix_halted"]; !ok {
		t.Fatalf("the scan did not find the known kind ci_autofix_halted; found %v", sortedKeys(found))
	}

	fixture := readKindsFixture(t)
	for _, k := range sortedKeys(found) {
		if !fixture[k] {
			t.Errorf("kind %q is published at %s but is not in %s: audit its class, then add it to the fixture, the PRD table and notifyKindClasses",
				k, strings.Join(found[k], ", "), kindsFixture)
		}
	}
	for _, k := range sortedKeys(fixture) {
		if _, ok := found[k]; !ok {
			t.Errorf("kind %q is in %s but no Notification literal publishes it any more", k, kindsFixture)
		}
	}
}

func TestNotifyClassKindsAreAudited(t *testing.T) {
	fixture := readKindsFixture(t)

	// Every fixture kind states its class, and classOfKind agrees.
	for _, k := range sortedKeys(fixture) {
		want, ok := notifyKindClasses[k]
		if !ok {
			t.Errorf("fixture kind %q has no audited class in notifyKindClasses", k)
			continue
		}
		if got := classOfKind(k); got != want {
			t.Errorf("classOfKind(%q) = %v, audited class is %v", k, got, want)
		}
	}
	for _, k := range sortedKeys(notifyKindClasses) {
		if !fixture[k] {
			t.Errorf("notifyKindClasses lists %q, which is not in %s", k, kindsFixture)
		}
	}

	// The automation set is a subset of the fixture: a kind the map treats as automation must
	// be one a producer publishes, else its row in the audit is stale.
	for _, k := range sortedKeys(automationKinds) {
		if !fixture[k] {
			t.Errorf("automation kind %q is not published by any producer in %s", k, kindsFixture)
		}
	}

	// Anything the map does not know is account, never a configurable class.
	if got := classOfKind("unknown_kind_xyz"); got != classAccount {
		t.Errorf("classOfKind(unknown_kind_xyz) = %v, want account", got)
	}
}
