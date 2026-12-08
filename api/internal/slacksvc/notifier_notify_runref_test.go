package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The judge review's reviewed-run lookup (issue #5021): which run and context it reads, what it is
// bounded by, and that every decision it could have outlived is made again after it. The renders are
// pinned by notifier_notify_runref_base_test.go.

type runRefCtxKey struct{}

// runRefEnv is a notifier on a fake store holding the one run a judge review names.
type runRefEnv struct {
	fs *fakeNotifStore
	fp *fakePoster
	n  *Notifier
}

func newRunRefEnv() *runRefEnv {
	fs := &fakeNotifStore{delivery: linked("U1"), rc: runRefRow("org/repo", "Fix the thing"), rcID: runRefRun}
	fp := &fakePoster{dmFor: map[string]string{"U1": "D1", "U2": "D2"}}
	return &runRefEnv{fs: fs, fp: fp, n: NewNotifier(fs, fp, fixedBase, nil)}
}

func runRefBlocksJSON(t *testing.T, e *runRefEnv) string {
	t.Helper()
	raw, err := json.Marshal(e.fp.blocksRaw)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRunRefLookupReadsTheEventsRunUnderABoundedContext(t *testing.T) {
	e := newRunRefEnv()
	parent := context.WithValue(context.Background(), runRefCtxKey{}, "drain")
	ev := runRefEvent()
	ev.deliveryID = uuid.New()

	before := time.Now()
	e.n.handleNotify(parent, ev)
	after := time.Now()

	if len(e.fs.rcAsked) != 1 || e.fs.rcAsked[0].id != ev.runID {
		t.Fatalf("lookups = %+v, want exactly one, for run %s", e.fs.rcAsked, ev.runID)
	}
	lctx := e.fs.rcAsked[0].ctx
	if lctx == parent || lctx.Value(runRefCtxKey{}) != "drain" {
		t.Fatalf("the lookup must run under a child of the drain's ctx")
	}
	dl, ok := lctx.Deadline()
	if !ok || dl.Before(before.Add(2*time.Second)) || dl.After(after.Add(2*time.Second)) {
		t.Fatalf("lookup deadline = %v (set %v), want between %v and %v", dl, ok, before.Add(2*time.Second), after.Add(2*time.Second))
	}
	if got := e.n.judgeLabelTimeout; got != 2*time.Second {
		t.Fatalf("default lookup timeout = %v, want 2s", got)
	}
	if len(e.fp.blocks) != 1 || !strings.Contains(runRefBlocksJSON(t, e), "slack_notify_run_ref") {
		t.Fatalf("want one labelled post, got %d: %s", len(e.fp.blocks), runRefBlocksJSON(t, e))
	}
	if len(e.fp.blocksCtxs) != 1 || e.fp.blocksCtxs[0] != parent {
		t.Fatal("the post must use the drain's ctx, not the lookup's")
	}
	if len(e.fs.markCtxs) != 1 || e.fs.markCtxs[0] != parent || len(e.fs.pruneCtxs) != 1 || e.fs.pruneCtxs[0] != parent {
		t.Fatalf("settle and prune must use the drain's ctx: %d stamps, %d prunes", len(e.fs.markCtxs), len(e.fs.pruneCtxs))
	}
}

func TestRunRefExpiredLookupPostsTodaysBytesOnTheDrainsContext(t *testing.T) {
	e := newRunRefEnv()
	e.n.judgeLabelTimeout = 20 * time.Millisecond
	e.fs.rcHook = func(ctx context.Context, _ uuid.UUID) (store.GetSlackRunContextRow, error) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Error("lookup ctx has no deadline")
		}
		return e.fs.rc, nil // a row that arrives after the deadline is not used
	}
	parent := context.WithValue(context.Background(), runRefCtxKey{}, "drain")
	ev := runRefEvent()
	ev.deliveryID = uuid.New()

	e.n.handleNotify(parent, ev)

	if len(e.fp.blocks) != 1 {
		t.Fatalf("posts = %d, want 1", len(e.fp.blocks))
	}
	if got := e.fp.blocks[0].fallback; got != wantFallback {
		t.Fatalf("fallback = %q, want %q", got, wantFallback)
	}
	if got := runRefBlocksJSON(t, e); got != "["+wantBlocks+"]" {
		t.Fatalf("blocks = %s, want [%s]", got, wantBlocks)
	}
	if parent.Err() != nil || e.fp.blocksCtxs[0] != parent {
		t.Fatal("the post must use the live drain ctx")
	}
	if len(e.fs.markCtxs) != 1 || e.fs.markCtxs[0] != parent || len(e.fs.pruneCtxs) != 1 || e.fs.pruneCtxs[0] != parent {
		t.Fatal("settle and prune must use the drain's ctx")
	}
}

func TestRunRefDestinationChangedDuringTheLookup(t *testing.T) {
	t.Run("unlinked: nothing posts and the durable row is settled once", func(t *testing.T) {
		e := newRunRefEnv()
		e.fs.rcHook = func(context.Context, uuid.UUID) (store.GetSlackRunContextRow, error) {
			e.fs.delivery = pgtype.Text{}
			return e.fs.rc, nil
		}
		ev := runRefEvent()
		ev.deliveryID = uuid.New()
		e.n.handleNotify(context.Background(), ev)
		if len(e.fp.blocks) != 0 || len(e.fs.marked) != 1 || e.fs.marked[0] != ev.deliveryID {
			t.Fatalf("posts %d marked %v, want no post and one settle", len(e.fp.blocks), e.fs.marked)
		}
	})
	t.Run("a failing delivery read: nothing posts and the row stays pending", func(t *testing.T) {
		e := newRunRefEnv()
		e.fs.rcHook = func(context.Context, uuid.UUID) (store.GetSlackRunContextRow, error) {
			e.fs.deliveryErr = errors.New("database unavailable")
			return e.fs.rc, nil
		}
		ev := runRefEvent()
		ev.deliveryID = uuid.New()
		e.n.handleNotify(context.Background(), ev)
		if len(e.fp.blocks) != 0 || len(e.fs.marked) != 0 {
			t.Fatalf("posts %d marked %v, want neither", len(e.fp.blocks), e.fs.marked)
		}
	})
	t.Run("relinked to another Slack user: the post goes to the new DM", func(t *testing.T) {
		e := newRunRefEnv()
		e.fs.rcHook = func(context.Context, uuid.UUID) (store.GetSlackRunContextRow, error) {
			e.fs.delivery = linked("U2")
			return e.fs.rc, nil
		}
		e.n.handleNotify(context.Background(), runRefEvent())
		if len(e.fp.blocks) != 1 || e.fp.blocks[0].channel != "D2" {
			t.Fatalf("posts = %+v, want one post to D2", e.fp.blocks)
		}
	})
}

// The fresh preference read after the lookup is itself a store round trip, so an owner who unlinks
// while it runs is caught by the destination check that follows it: nothing posts and the durable row
// is settled once as delivered, not suppressed.
func TestRunRefDestinationChangedDuringTheFreshPreferenceRead(t *testing.T) {
	e := newNotifyEnv(t, pingPrefsRow())
	e.fs.rc, e.fs.rcID = runRefRow("org/repo", "Fix the thing"), runRefRun
	e.pf.onRead = func() {
		if len(e.pf.reads) == 2 { // the fresh read; the first one is before the lookup
			e.fs.delivery = pgtype.Text{}
		}
	}
	ev := runRefEvent()
	ev.deliveryID = uuid.New()

	e.n.handleNotify(context.Background(), ev)

	if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 0 || len(e.fs.marked) != 1 || e.fs.marked[0] != ev.deliveryID {
		t.Fatalf("posts %d suppressed %v marked %v, want no post, nothing suppressed and one settle", len(e.fp.blocks), e.pf.suppressed, e.fs.marked)
	}
	wantReads(t, e.pf, "the first read and the fresh one", ev.userID, ev.userID)
	if len(e.fs.rcAsked) != 1 {
		t.Fatalf("lookups = %d, want 1", len(e.fs.rcAsked))
	}
}

// A judge review is an automation notification, so a preference or window changed while the lookup
// ran must still hold the post back.
func TestRunRefRoutingChangedDuringTheLookup(t *testing.T) {
	ev := func(q *quietRun, durable bool) notifyEvent {
		id := uuid.New()
		e := notifyEvent{userID: parityUser, title: "Run review ready", kind: "judge_review", notificationID: id, runID: q.id}
		if durable {
			e.deliveryID = id
		}
		return e
	}
	hooked := func(q *quietRun, change func()) {
		q.ls.rcHook = func(context.Context, uuid.UUID) (store.GetSlackRunContextRow, error) {
			change()
			return q.ls.rc, nil
		}
	}
	for _, durable := range []bool{true, false} {
		name := "non-durable"
		if durable {
			name = "durable"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("turned Off", func(t *testing.T) {
				q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
				hooked(q, func() { q.fq.ctxRow.Automation = apitypes.SlackNotifyOff })
				e := ev(q, durable)
				parent := context.WithValue(context.Background(), runRefCtxKey{}, "drain")
				q.n.handleNotify(parent, e)
				if durable && (len(q.fq.suppressedCtxs) != 1 || q.fq.suppressedCtxs[0] != parent) {
					t.Fatalf("suppression ctxs = %d, want exactly one, the drain's", len(q.fq.suppressedCtxs))
				}
				if len(q.fp.blocks) != 0 || len(q.ls.rcAsked) != 1 {
					t.Fatalf("posts %d lookups %d, want none posted after one lookup", len(q.fp.blocks), len(q.ls.rcAsked))
				}
				if durable {
					want := []store.MarkNotificationSlackSuppressedParams{{ID: e.deliveryID, Reason: notifysvc.SlackSuppressedReasonPreference}}
					if len(q.fq.suppressed) != 1 || q.fq.suppressed[0] != want[0] || len(q.ls.pruned) != 1 {
						t.Fatalf("suppressed %+v prunes %d, want %+v and one prune", q.fq.suppressed, len(q.ls.pruned), want)
					}
				} else if len(q.fq.suppressed) != 0 || len(q.fq.live) != 0 || len(q.ls.pruned) != 0 {
					t.Fatalf("a non-durable notice leaves nothing: suppressed %v rows %v", q.fq.suppressed, liveKeys(q.fq))
				}
			})
			t.Run("turned Digest only", func(t *testing.T) {
				q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
				hooked(q, func() { q.fq.ctxRow = digestContext(true) })
				e := ev(q, durable)
				q.n.handleNotify(context.Background(), e)
				if len(q.fp.blocks) != 0 {
					t.Fatalf("a Digest only notice was posted: %d", len(q.fp.blocks))
				}
				if durable {
					if len(q.fq.durable) != 1 || q.fq.durable[0].Route != "digest" || q.fq.durable[0].Reason != notifysvc.SlackSuppressedReasonDigest {
						t.Fatalf("durable = %+v, want one on route digest, reason preference_digest", q.fq.durable)
					}
				} else if row, ok := q.fq.live[liveKey(parityUser, "notif:"+e.notificationID.String())]; !ok || row.Route != "digest" {
					t.Fatalf("row = %+v (%v), want one on route digest", row, ok)
				}
			})
			t.Run("a quiet window began", func(t *testing.T) {
				start := quietContext(false)
				start.QuietStart, start.QuietEnd = pgtype.Time{}, pgtype.Time{}
				q := newQuietRun(t, parityCard, start, quietInside)
				hooked(q, func() { q.fq.ctxRow.QuietStart, q.fq.ctxRow.QuietEnd = clockTime(22, 0), clockTime(8, 0) })
				e := ev(q, durable)
				q.n.handleNotify(context.Background(), e)
				if len(q.fp.blocks) != 0 {
					t.Fatalf("posted inside the new window: %d", len(q.fp.blocks))
				}
				if durable {
					d := q.fq.durable
					if len(d) != 1 || d[0].Route != "quiet" || d[0].Reason != notifysvc.SlackSuppressedReasonQuiet || !d[0].WindowEnd.Time.Equal(quietWindowEnd) {
						t.Fatalf("durable = %+v, want one on route quiet, reason preference_quiet, ending %v", d, quietWindowEnd)
					}
				} else if row, ok := q.fq.live[liveKey(parityUser, "notif:"+e.notificationID.String())]; !ok || row.Route != "quiet" || !row.WindowEnd.Time.Equal(quietWindowEnd) {
					t.Fatalf("row = %+v (%v), want one on route quiet ending %v", row, ok, quietWindowEnd)
				}
			})
			t.Run("the second read fails: the post goes out with its label", func(t *testing.T) {
				q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
				hooked(q, func() { q.fq.ctxErr = errors.New("database unavailable") })
				q.n.handleNotify(context.Background(), ev(q, durable))
				if len(q.fp.blocks) != 1 {
					t.Fatalf("posts = %d, want 1: a failed read never holds a post", len(q.fp.blocks))
				}
				if got := runRefPlain(t, q.fp.blocksRaw[0]); got != "acme/api#4900 Parity: quiet" {
					t.Fatalf("label = %q", got)
				}
				if len(q.fq.live) != 0 || len(q.fq.durable) != 0 {
					t.Fatalf("a failed read defers nothing: rows %v durable %d", liveKeys(q.fq), len(q.fq.durable))
				}
			})
		})
	}

	t.Run("preferences only: turned Off", func(t *testing.T) {
		e := newNotifyEnv(t, pingPrefsRow())
		e.fs.rc, e.fs.rcID = runRefRow("org/repo", "Fix the thing"), runRefRun
		e.fs.rcHook = func(context.Context, uuid.UUID) (store.GetSlackRunContextRow, error) {
			e.pf.row = offAutomationRow()
			return e.fs.rc, nil
		}
		ev := runRefEvent()
		ev.deliveryID = uuid.New()
		parent := context.WithValue(context.Background(), runRefCtxKey{}, "drain")
		e.n.handleNotify(parent, ev)
		if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 1 || e.pf.suppressed[0].Reason != "preference" {
			t.Fatalf("posts %d suppressed %+v, want none and one preference settle", len(e.fp.blocks), e.pf.suppressed)
		}
		if len(e.pf.suppressedCtxs) != 1 || e.pf.suppressedCtxs[0] != parent {
			t.Fatalf("suppression ctxs = %d, want exactly one, the drain's", len(e.pf.suppressedCtxs))
		}
	})
}

// The fresh view read after the lookup runs on the drain's ctx, not the lookup's bounded child.
func TestRunRefFreshViewReadUsesTheDrainsContext(t *testing.T) {
	q := newQuietRun(t, parityCard, quietContext(false), quietMidday)
	parent := context.WithValue(context.Background(), runRefCtxKey{}, "drain")
	id := uuid.New()
	ev := notifyEvent{userID: parityUser, title: "Run review ready", kind: "judge_review", notificationID: id, deliveryID: id, runID: q.id}

	q.n.handleNotify(parent, ev)

	if len(q.ls.rcAsked) != 1 {
		t.Fatalf("lookups = %d, want 1", len(q.ls.rcAsked))
	}
	if len(q.fq.ctxCtxs) < 2 {
		t.Fatalf("view reads = %d, want one before and one after the lookup", len(q.fq.ctxCtxs))
	}
	for i, c := range q.fq.ctxCtxs {
		if c != parent {
			t.Fatalf("view read %d did not use the drain's ctx", i)
		}
	}
}

// A notification already routed away before the lookup never makes it.
func TestRunRefAlreadyRoutedMakesNoLookup(t *testing.T) {
	judge := func(q *quietRun) notifyEvent {
		id := uuid.New()
		return notifyEvent{userID: parityUser, title: "Run review ready", kind: "judge_review", notificationID: id, deliveryID: id, runID: q.id}
	}
	t.Run("Digest only still defers", func(t *testing.T) {
		q := newQuietRun(t, parityCard, digestContext(true), quietMidday)
		q.n.handleNotify(context.Background(), judge(q))
		if len(q.ls.rcAsked) != 0 || len(q.fp.blocks) != 0 || len(q.fq.durable) != 1 || q.fq.durable[0].Route != "digest" {
			t.Fatalf("lookups %d posts %d durable %+v", len(q.ls.rcAsked), len(q.fp.blocks), q.fq.durable)
		}
	})
	t.Run("Off", func(t *testing.T) {
		row := quietContext(false)
		row.Automation = apitypes.SlackNotifyOff
		q := newQuietRun(t, parityCard, row, quietMidday)
		q.n.handleNotify(context.Background(), judge(q))
		if len(q.ls.rcAsked) != 0 || len(q.fp.blocks) != 0 || len(q.fq.suppressed) != 1 {
			t.Fatalf("lookups %d posts %d suppressed %v", len(q.ls.rcAsked), len(q.fp.blocks), q.fq.suppressed)
		}
	})
	t.Run("inside a quiet window", func(t *testing.T) {
		q := newQuietRun(t, parityCard, quietContext(false), quietInside)
		q.n.handleNotify(context.Background(), judge(q))
		if len(q.ls.rcAsked) != 0 || len(q.fp.blocks) != 0 || len(q.fq.durable) != 1 || q.fq.durable[0].Route != "quiet" {
			t.Fatalf("lookups %d posts %d durable %+v", len(q.ls.rcAsked), len(q.fp.blocks), q.fq.durable)
		}
	})
}

func TestRunRefOnlyAJudgeReviewWithARunLooksTheRunUp(t *testing.T) {
	for name, edit := range map[string]func(*notifyEvent){
		"another kind":      func(e *notifyEvent) { e.kind = "ci_autofix_halted" },
		"an account kind":   func(e *notifyEvent) { e.kind = "vault_locked" },
		"a judge, no run":   func(e *notifyEvent) { e.runID = uuid.Nil },
		"an empty kind":     func(e *notifyEvent) { e.kind = "" },
		"a future kind too": func(e *notifyEvent) { e.kind = "some_future_kind" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newRunRefEnv()
			ev := runRefEvent()
			edit(&ev)
			e.n.handleNotify(context.Background(), ev)
			if len(e.fs.rcAsked) != 0 || len(e.fp.blocks) != 1 {
				t.Fatalf("lookups %d posts %d, want no lookup and one post", len(e.fs.rcAsked), len(e.fp.blocks))
			}
		})
	}
}
