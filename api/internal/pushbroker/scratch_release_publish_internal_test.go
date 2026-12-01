package pushbroker

// Release (issue #4910 D4): after a success, after every refusal site and after a cancel, the
// scratch holds nothing (no charge, no req-* directory, no descriptor on a request directory);
// for the held and terminal preparations that is true only after Close, and the store stays open
// through the send.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// divergentPack is a worker pack for a tip that branches off base, so it does not descend the
// checkpoint at c1.
func (sc *pubScenario) divergentTip(t *testing.T) (tip string, pack []byte) {
	t.Helper()
	sc.f.git("checkout", "-b", "divergent", sc.base)
	tip = sc.f.commit("d.txt", []byte("divergent\n"), "divergent")
	return tip, sc.f.pack(tip, sc.base)
}

func TestPublishReleasesAfterEveryOutcome(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, sc *pubScenario, o *Options, cancel context.CancelFunc)
		check func(t *testing.T, res Result, err error)
	}{
		{
			name:  "success",
			setup: func(*testing.T, *pubScenario, *Options, context.CancelFunc) {},
			check: func(t *testing.T, res Result, err error) { requireNoErr(t, err); requireAdvanced(t, res) },
		},
		{
			name: "already current",
			setup: func(t *testing.T, sc *pubScenario, o *Options, _ context.CancelFunc) {
				sc.f.git("push", "origin", sc.tip+":"+pubCheckpoint)
			},
			check: func(t *testing.T, res Result, err error) {
				if err != nil || !res.AlreadyCurrent {
					t.Fatalf("Publish = %+v, %v; want AlreadyCurrent", res, err)
				}
			},
		},
		{
			name: "a tip that does not descend the checkpoint",
			setup: func(t *testing.T, sc *pubScenario, o *Options, _ context.CancelFunc) {
				o.DeclaredTip, o.Pack = sc.divergentTip(t)
			},
			check: func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrNotDescendant) },
		},
		{
			name: "a declared tip the pack does not carry",
			setup: func(_ *testing.T, _ *pubScenario, o *Options, _ context.CancelFunc) {
				o.DeclaredTip = strings.Repeat("1", 40)
			},
			check: func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrTipMissing) },
		},
		{
			name: "the ci-config guard",
			setup: func(_ *testing.T, _ *pubScenario, o *Options, _ context.CancelFunc) {
				o.CIConfigGuard, o.CIConfigPaths = true, []string{"c.txt"}
			},
			check: func(t *testing.T, _ Result, err error) { requireIs(t, err, ErrCIConfigGuard) },
		},
		{
			name: "a cancel once the fetch is done",
			setup: func(_ *testing.T, _ *pubScenario, o *Options, cancel context.CancelFunc) {
				o.OnFetched = func(FetchReport) { cancel() }
			},
			check: func(t *testing.T, _ Result, err error) { requireIs(t, err, context.Canceled) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := newPubScenario(t)
			s := newTestScratch(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o := sc.opts(sc.f.url(), s)
			tc.setup(t, sc, &o, cancel)
			res, err := Publish(ctx, o)
			tc.check(t, res, err)
			requireReleased(t, s)
			if s.latchedReqs.Load() != 0 {
				t.Fatal("no outcome here involves a disk error")
			}
		})
	}
}

type heldFixture struct {
	f         *pubFix
	base, tip string
	pack      []byte
}

func newHeldFixture(t *testing.T) *heldFixture {
	t.Helper()
	f := newPubFix(t)
	base := f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	tip := f.commit("held.txt", []byte("held\n"), "wip")
	return &heldFixture{f: f, base: base, tip: tip, pack: f.pack(tip, base)}
}

func (h *heldFixture) heldOpts(url string, s *Scratch) HeldPackOptions {
	return HeldPackOptions{
		CloneURL: url, RunID: uuid.New(), Generation: 1, Branch: "main", DefaultBranch: "main",
		Tip: h.tip, Pack: h.pack, Scratch: s,
	}
}

func (h *heldFixture) terminalOpts(url string, s *Scratch) TerminalPackOptions {
	return TerminalPackOptions{
		CloneURL: url, RunID: uuid.New(), DefaultBranch: "main", Tip: h.tip, Pack: h.pack, Scratch: s,
	}
}

// requireHeldOpen is what a successful preparation looks like until its Close: one request
// directory on disk, still charged.
func requireHeldOpen(t *testing.T, s *Scratch) {
	t.Helper()
	if dirs := reqDirs(t, s); len(dirs) != 1 {
		t.Fatalf("an open prepared pack must hold exactly one request directory, found %v", dirs)
	}
	if s.Used() == 0 {
		t.Fatal("an open prepared pack must stay charged")
	}
}

func TestPrepareHeldPackOwnsItsRequestUntilClose(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		p, err := PrepareHeldPack(context.Background(), h.heldOpts(h.f.url(), s))
		if err != nil {
			t.Fatal(err)
		}
		requireHeldOpen(t, s)
		p.Close()
		requireReleased(t, s)
	})
	refusals := []struct {
		name  string
		setup func(h *heldFixture, o *HeldPackOptions, cancel context.CancelFunc)
		want  error
	}{
		{"a tip the pack does not carry", func(_ *heldFixture, o *HeldPackOptions, _ context.CancelFunc) { o.Tip = strings.Repeat("1", 40) }, ErrTipMissing},
		{"the ci-config guard", func(_ *heldFixture, o *HeldPackOptions, _ context.CancelFunc) {
			o.CIConfigGuard, o.CIConfigPaths = true, []string{"held.txt"}
		}, ErrCIConfigGuard},
		{"a cancel while the fetched pack installs", func(_ *heldFixture, o *HeldPackOptions, cancel context.CancelFunc) {
			o.Scratch.setBackwardSeekHook(cancel)
		}, context.Canceled},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldFixture(t)
			s := newTestScratch(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o := h.heldOpts(h.f.url(), s)
			tc.setup(h, &o, cancel)
			p, err := PrepareHeldPack(ctx, o)
			if p != nil || !errors.Is(err, tc.want) {
				p.Close()
				t.Fatalf("PrepareHeldPack = %v, %v; want no result and %v", p, err, tc.want)
			}
			requireReleased(t, s) // no Close was needed: the refusal released the request itself
		})
	}
}

func TestPrepareTerminalPackOwnsItsRequestUntilClose(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		p, err := PrepareTerminalPack(context.Background(), h.terminalOpts(h.f.url(), s))
		if err != nil {
			t.Fatal(err)
		}
		requireHeldOpen(t, s)
		p.Close()
		requireReleased(t, s)
	})
	refusals := []struct {
		name  string
		setup func(t *testing.T, h *heldFixture, o *TerminalPackOptions, cancel context.CancelFunc)
		want  error
	}{
		{"a tip the pack does not carry", func(_ *testing.T, _ *heldFixture, o *TerminalPackOptions, _ context.CancelFunc) {
			o.Tip = strings.Repeat("1", 40)
		}, ErrTipMissing},
		{"the ci-config guard", func(_ *testing.T, _ *heldFixture, o *TerminalPackOptions, _ context.CancelFunc) {
			o.CIConfigGuard, o.CIConfigPaths = true, []string{"held.txt"}
		}, ErrCIConfigGuard},
		{"an object the walk cannot find", func(t *testing.T, h *heldFixture, o *TerminalPackOptions, _ context.CancelFunc) {
			revs := pubGit(t, h.f.work, "rev-list", h.tip, "^"+h.base, "--objects")
			var keep []string
			for _, line := range strings.Split(strings.TrimSpace(revs), "\n") {
				if !strings.HasSuffix(line, " held.txt") {
					keep = append(keep, line)
				}
			}
			o.Pack = []byte(pubGitIn(t, h.f.work, []byte(strings.Join(keep, "\n")+"\n"), "pack-objects", "--stdout"))
		}, ErrPackInvalid},
		{"a declared root the walk cannot reach", func(_ *testing.T, _ *heldFixture, o *TerminalPackOptions, _ context.CancelFunc) {
			o.Roots = []TerminalRoot{{Commit: strings.Repeat("2", 40), Tree: strings.Repeat("3", 40)}}
		}, ErrTerminalRootUnreachable},
		{"a prior ref that moved", func(t *testing.T, h *heldFixture, o *TerminalPackOptions, _ context.CancelFunc) {
			h.f.git("checkout", "-b", "elsewhere", h.base)
			other := h.f.commit("other.txt", []byte("other\n"), "other")
			h.f.git("push", "origin", other+":"+TerminalRef(o.RunID))
			o.PriorTip = h.base
		}, ErrTerminalPriorMoved},
		{"a prior ref that is not an ancestor of the tip", func(t *testing.T, h *heldFixture, o *TerminalPackOptions, _ context.CancelFunc) {
			h.f.git("checkout", "-b", "elsewhere", h.base)
			other := h.f.commit("other.txt", []byte("other\n"), "other")
			h.f.git("push", "origin", other+":"+TerminalRef(o.RunID))
			o.PriorTip = other
		}, ErrNotDescendant},
		{"a cancel while the fetched pack installs", func(_ *testing.T, _ *heldFixture, o *TerminalPackOptions, cancel context.CancelFunc) {
			o.Scratch.setBackwardSeekHook(cancel)
		}, context.Canceled},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldFixture(t)
			s := newTestScratch(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o := h.terminalOpts(h.f.url(), s)
			tc.setup(t, h, &o, cancel)
			p, err := PrepareTerminalPack(ctx, o)
			if p != nil || !errors.Is(err, tc.want) {
				p.Close()
				t.Fatalf("PrepareTerminalPack = %v, %v; want no result and %v", p, err, tc.want)
			}
			requireReleased(t, s)
		})
	}
}

// The prepared pack keeps its store open across the send, which never reads it, and Close ends it:
// the receive-pack wrapper counts the request directories that exist while it runs.
func TestPreparedPackStoreIsOpenDuringTheSendAndClosedAfter(t *testing.T) {
	t.Run("held", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		co := h.f.countingOrigin(s.privPath)
		p, err := PrepareHeldPack(context.Background(), h.heldOpts(co.url, s))
		if err != nil {
			t.Fatal(err)
		}
		requireHeldOpen(t, s)
		out, err := SendHeldCreate(context.Background(), p)
		if err != nil || out != HeldCreateCreated {
			t.Fatalf("SendHeldCreate = %v, %v", out, err)
		}
		if got := co.receives(); len(got) != 1 || got[0] != 1 {
			t.Fatalf("request directories open while receive-pack ran = %v, want [1]", got)
		}
		requireHeldOpen(t, s) // the send is over and the store is still open until Close
		p.Close()
		requireReleased(t, s)
	})
	t.Run("terminal", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		co := h.f.countingOrigin(s.privPath)
		p, err := PrepareTerminalPack(context.Background(), h.terminalOpts(co.url, s))
		if err != nil {
			t.Fatal(err)
		}
		requireHeldOpen(t, s)
		out, err := SendTerminalCreate(context.Background(), p)
		if err != nil || out != TerminalApplied {
			t.Fatalf("SendTerminalCreate = %v, %v", out, err)
		}
		if got := co.receives(); len(got) != 1 || got[0] != 1 {
			t.Fatalf("request directories open while receive-pack ran = %v, want [1]", got)
		}
		requireHeldOpen(t, s)
		p.Close()
		requireReleased(t, s)
	})
}

// A panic in the caller's OnFetched hook, after the base fetch succeeded, unwinds through the
// request's deferred cleanup with no error set. The request (its charge, its directory and its
// descriptors) must still be released: the api recovers handler panics, so a request that leaked
// here would hold budget until the next boot.
func TestAPanicAfterTheFetchReleasesTheRequest(t *testing.T) {
	hook := func(FetchReport) { panic("boom") }
	panics := func(t *testing.T, call func()) {
		t.Helper()
		defer func() {
			if r := recover(); r != "boom" {
				t.Fatalf("recovered %v, want the OnFetched panic to propagate", r)
			}
		}()
		call()
	}
	t.Run("publish", func(t *testing.T) {
		sc := newPubScenario(t)
		s := newTestScratch(t)
		o := sc.opts(sc.f.url(), s)
		o.OnFetched = hook
		panics(t, func() { _, _ = Publish(context.Background(), o) })
		requireReleased(t, s)
	})
	t.Run("held", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		o := h.heldOpts(h.f.url(), s)
		o.OnFetched = hook
		panics(t, func() { _, _ = PrepareHeldPack(context.Background(), o) })
		requireReleased(t, s)
	})
	t.Run("terminal", func(t *testing.T) {
		h := newHeldFixture(t)
		s := newTestScratch(t)
		o := h.terminalOpts(h.f.url(), s)
		o.OnFetched = hook
		panics(t, func() { _, _ = PrepareTerminalPack(context.Background(), o) })
		requireReleased(t, s)
	})
}

// While a prepared pack is open its descriptors are on the request directory; Close leaves none.
func TestPreparedPackLeavesNoDescriptorAfterClose(t *testing.T) {
	h := newHeldFixture(t)
	s := newTestScratch(t)
	p, err := PrepareHeldPack(context.Background(), h.heldOpts(h.f.url(), s))
	if err != nil {
		t.Fatal(err)
	}
	if fds, ok := requestFDs(t, s); ok && len(fds) == 0 {
		t.Fatal("an open prepared pack holds at least its request root; no descriptor was found, so this test would prove nothing")
	}
	p.Close()
	if fds, ok := requestFDs(t, s); ok && len(fds) != 0 {
		t.Fatalf("descriptors remain on the request directory after Close: %v", fds)
	}
	requireReleased(t, s)
}
