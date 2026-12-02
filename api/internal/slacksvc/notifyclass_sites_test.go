package slacksvc

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Post-site guard (PRD #4849). Notification preferences gate Slack posts by event class, so a
// new Poster.Post or Poster.PostBlocks call in this package must be either classified (and
// gated by the class functions in notifyclass.go) or deliberately exempt. This test finds every
// such call by syntax and compares the result with the two declared tables below; it fails on a
// call in neither table and on a table entry that no longer exists.
//
// A call site is a call of Post or PostBlocks on a receiver expression that ends in `poster`
// (n.poster, r.poster, l.poster, c.poster, or a bare poster). PostEphemeral is a different
// method and is not a site. Sites are keyed "file:enclosingFunc" with their call count.

// classifiedSites are the run-thread and health posts the class gate covers.
var classifiedSites = map[string]int{
	// Park, publication and terminal thread lines: the first-root publication line and the
	// existing-anchor line (classOfParkReply, classOfTerminal).
	"notifier_state.go:handlePass": 2,
	// The resume line (classOfResume).
	"notifier_state.go:handleLimitResume": 1,
	// The question card (classOfQuestion, always posted).
	"notifier_state.go:handleQuestion": 1,
	// The plan body in the thread and the gate card (classOfGate, always posted).
	"notifier_state.go:handleGate": 2,
	// The milestone line (classOfMilestone).
	"notifier_state.go:handleMilestone": 1,
	// The health nudge (classOfHealthNudge).
	"notifier_health.go:handleHealth": 1,
}

// exemptSites are posts that no preference class applies to, with the reason.
var exemptSites = map[string]struct {
	count  int
	reason string
}{
	"notifier_anchor.go:sendRoot":       {1, "the run's root message, which the card owns; never gated"},
	"notifier_notify.go:handleNotify":   {1, "a notification DM, classified by kind (classOfKind) rather than by thread event"},
	"chatpost.go:postProposalCard":      {1, "chat: a reply the owner is waiting on"},
	"chatpost.go:postRunRequestCard":    {1, "chat: a reply the owner is waiting on"},
	"chatpost.go:postCancelRequestCard": {1, "chat: a reply the owner is waiting on"},
	"chatpost.go:postSteerRequestCard":  {1, "chat: a reply the owner is waiting on"},
	"chatpost.go:startChatTurn":         {1, "chat: a reply the owner is waiting on"},
	"chatpost.go:flushChatTurn":         {1, "chat: a reply the owner is waiting on"},
	"chat_open.go:openChat":             {1, "chat: a reply the owner is waiting on"},
	"chat_open.go:postThreadReply":      {1, "chat: a reply the owner is waiting on"},
	"chatactions.go:continueChat":       {1, "chat: a reply the owner is waiting on"},
	"linker.go:SendLinkConfirmation":    {1, "account link confirmation DM"},
	"linker.go:SendTestDM":              {1, "the owner's own test message"},
}

// endsInPoster reports whether a call receiver is `poster` or `<expr>.poster`.
func endsInPoster(x ast.Expr) bool {
	switch v := x.(type) {
	case *ast.Ident:
		return v.Name == "poster"
	case *ast.SelectorExpr:
		return v.Sel.Name == "poster"
	}
	return false
}

// postSites parses every non-test Go file of this package and counts its Post and PostBlocks
// calls on a poster receiver by "file:enclosingFunc".
func postSites(t *testing.T) map[string]int {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sites := map[string]int{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Post" && sel.Sel.Name != "PostBlocks") || !endsInPoster(sel.X) {
					return true
				}
				sites[fmt.Sprintf("%s:%s", p, fd.Name.Name)]++
				return true
			})
		}
	}
	return sites
}

func TestEveryPostSiteIsClassifiedOrExempt(t *testing.T) {
	sites := postSites(t)

	// A scan that found nothing must not pass for two empty tables.
	if sites["notifier_state.go:handlePass"] == 0 {
		t.Fatalf("the scan did not find the known site notifier_state.go:handlePass; found %v", sites)
	}

	declared := map[string]int{}
	for k, n := range classifiedSites {
		declared[k] += n
	}
	for k, e := range exemptSites {
		if _, dup := classifiedSites[k]; dup {
			t.Errorf("%s is in both the classified and the exempt table", k)
		}
		declared[k] += e.count
	}

	keys := map[string]bool{}
	for k := range sites {
		keys[k] = true
	}
	for k := range declared {
		keys[k] = true
	}
	all := make([]string, 0, len(keys))
	for k := range keys {
		all = append(all, k)
	}
	sort.Strings(all)
	for _, k := range all {
		got, want := sites[k], declared[k]
		switch {
		case want == 0:
			t.Errorf("%s makes %d Post/PostBlocks call(s) that are neither classified nor exempt: add the site to classifiedSites after gating it by class, or to exemptSites with a reason", k, got)
		case got == 0:
			t.Errorf("%s is declared (%d call(s)) but makes no Post/PostBlocks call any more: remove it from the table", k, want)
		case got != want:
			t.Errorf("%s makes %d Post/PostBlocks call(s), the table declares %d", k, got, want)
		}
	}
}
