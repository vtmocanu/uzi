package slacksvc

import (
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Card only still holds an ordinary completion back; the completions it never holds back
// (scope-capped, advisory) are the terminal reply and go out as a broadcast (#5022).
func TestBroadcastTerminalReplyUnderCardOnly(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(r *prefsRun)
		wants int
	}{
		{"ordinary completion posts nothing", func(*prefsRun) {}, 0},
		{"scope-capped completion", func(r *prefsRun) { r.rc.StopKind = txt("scope_capped") }, 1},
		{"completion with an advisory", func(r *prefsRun) {
			r.ls.codeCC = &store.CrossCheck{Outcome: txt("failed"), ReasonClass: txt("model_timeout")}
		}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newPrefsRun(t, parityCard, quietPrefsRow(), parityRunSpec{})
			parityMR(r.parityRun)
			c.edit(r)
			r.fire("completed")
			r.wantPosts(c.wants, c.name)
			for _, p := range r.fp.posts {
				if p.ThreadTS != "root" || !p.Broadcast {
					t.Fatalf("the terminal reply must be a broadcast under the root: %+v", p)
				}
			}
		})
	}
}

// Inside a quiet window a terminal event posts nothing, and the drain at the window's end sends
// only the scheduled summary: no thread reply, broadcast or not (#5022).
func TestBroadcastTerminalReplyDeferredByQuietHoursPostsOnlyTheSummary(t *testing.T) {
	for _, decisions := range []bool{false, true} {
		e := newQuietSched(t, decisions)
		parityMR(e.parityRun)
		e.fire("completed")
		if len(e.sp.posts) != 0 || len(e.sp.requests("")) != 0 {
			t.Fatalf("decisions=%v: nothing may post inside the window: %v %+v", decisions, postSteps(e.sp.posts), e.sp.requests(""))
		}
		e.afterWindow()
		before := len(e.sp.posts)
		e.tick()
		if len(e.sp.posts) != before {
			t.Fatalf("decisions=%v: the drain posted a thread reply: %v", decisions, postSteps(e.sp.posts[before:]))
		}
		reqs := e.sp.requests("")
		if len(reqs) != 1 || reqs[0].kind != "summary" {
			t.Fatalf("decisions=%v: requests = %+v, want exactly one summary", decisions, reqs)
		}
	}
}
