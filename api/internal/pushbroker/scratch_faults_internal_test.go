package pushbroker

// Disk faults against the brokered calls (issue #4910 D4): the ancestry fail-closed rule, the
// I/O-error latch and where its checks sit. Each test owns its Scratch (the latch count is
// per-Scratch, so a test that latches on purpose never touches the default one the TestMain
// leak check watches), reads origin through the real git, and counts receive-pack invocations
// with the wrapper of countingOrigin, so "nothing was sent" is an observation, not an inference.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/uuid"
)

const (
	pubBranch     = "agent/issue-1"
	pubBranchRef  = "refs/remotes/origin/" + pubBranch
	pubCheckpoint = "refs/uzi-checkpoints/" + pubBranch
)

func pathErr(op, name string, errno syscall.Errno) error {
	return &fs.PathError{Op: op, Path: name, Err: errno}
}

// pubScenario is a work branch and its checkpoint on origin, both at c1, and a declared tip that
// is a child of c1 with the worker's pack (tip excluding c1).
type pubScenario struct {
	f             *pubFix
	base, c1, tip string
	pack          []byte
}

func newPubScenario(t *testing.T) *pubScenario {
	t.Helper()
	f := newPubFix(t)
	base := f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	f.git("checkout", "-b", pubBranch)
	c1 := f.commit("b.txt", []byte("one\n"), "c1")
	f.git("push", "origin", c1+":refs/heads/"+pubBranch, c1+":"+pubCheckpoint)
	tip := f.commit("c.txt", []byte("two\n"), "c2")
	return &pubScenario{f: f, base: base, c1: c1, tip: tip, pack: f.pack(tip, c1)}
}

func (sc *pubScenario) opts(url string, s *Scratch) Options {
	return Options{CloneURL: url, Branch: pubBranch, DefaultBranch: "main", DeclaredTip: sc.tip, Pack: sc.pack, Scratch: s}
}

// requireNoSend fails when origin saw a receive-pack or its checkpoint ref moved.
func (sc *pubScenario) requireNoSend(t *testing.T, co *countingOrigin) {
	t.Helper()
	if got := co.receives(); len(got) != 0 {
		t.Errorf("receive-pack was invoked %d time(s); nothing may be sent", len(got))
	}
	if got := sc.f.originRef(pubCheckpoint); got != sc.c1 {
		t.Errorf("origin checkpoint = %q, want it untouched at %s", got, sc.c1)
	}
}

// requestFDs lists this process's open descriptors on a request directory of s or anything below
// one (the scratch's own root and lock descriptors are not a request's). ok is false where the
// process's descriptors cannot be listed.
func requestFDs(t testing.TB, s *Scratch) (fds []string, ok bool) {
	t.Helper()
	all, ok := fdsUnder(t, s.privPath)
	for _, fd := range all {
		if strings.HasPrefix(fd, filepath.Join(s.privPath, scratchReqPrefix)) {
			fds = append(fds, fd)
		}
	}
	return fds, ok
}

// requireReleased is how a call that failed or finished ends: nothing charged, nothing queued,
// no req-* directory and no descriptor on a request directory.
func requireReleased(t *testing.T, s *Scratch) {
	t.Helper()
	requireClean(t, s)
	if fds, ok := requestFDs(t, s); ok && len(fds) != 0 {
		t.Errorf("descriptors still open on a request directory: %v", fds)
	}
}

// onlyReqDir returns the single req-* directory of a request that is in flight.
func onlyReqDir(t *testing.T, s *Scratch) string {
	t.Helper()
	dirs := reqDirs(t, s)
	if len(dirs) != 1 {
		t.Fatalf("want exactly one request directory in flight, found %v", dirs)
	}
	return filepath.Join(s.privPath, dirs[0])
}

func TestPublishControlSendsExactlyOnceOnTheDiskScratch(t *testing.T) {
	sc := newPubScenario(t)
	s := newTestScratch(t)
	co := sc.f.countingOrigin(s.privPath)
	var rep FetchReport
	o := sc.opts(co.url, s)
	o.OnFetched = func(r FetchReport) { rep = r }
	res, err := Publish(context.Background(), o)
	if err != nil || res.Disposition != PublishAdvanced {
		t.Fatalf("Publish = %+v, %v; want an advanced publish", res, err)
	}
	if got := co.receives(); len(got) != 1 {
		t.Fatalf("receive-pack invocations = %v, want exactly one", got)
	}
	if got := sc.f.originRef(pubCheckpoint); got != sc.tip {
		t.Fatalf("origin checkpoint = %q, want the declared tip %s", got, sc.tip)
	}
	if rep.ScratchBytes < s.unit {
		t.Fatalf("FetchReport.ScratchBytes = %d, want at least one allocation unit (%d)", rep.ScratchBytes, s.unit)
	}
	requireReleased(t, s)
	if s.latchedReqs.Load() != 0 {
		t.Fatal("a clean publish must not latch")
	}
}

// go-git turns ANY failed read of a loose ref into a packed-refs lookup, which a request store
// answers "not found": a Stat, an Open or a Read of the advertised work-branch ref or checkpoint
// ref that fails must fail the publish, before the ancestry checks and before the wire. The
// faults are armed after FetchContext returned, because go-git's own fetch Stat-s the same refs.
func TestPublishAncestryReadFaultsFailClosed(t *testing.T) {
	for _, ref := range []struct{ name, path string }{
		{"branch ref", pubBranchRef},
		{"checkpoint ref", pubCheckpoint},
	} {
		for _, op := range []string{"stat", "open", "read"} {
			t.Run(ref.name+"/"+op, func(t *testing.T) {
				sc := newPubScenario(t)
				s := newTestScratch(t)
				co := sc.f.countingOrigin(s.privPath)
				o := sc.opts(co.url, s)
				o.OnFetched = func(FetchReport) {
					s.setFaultHook(func(gotOp, name string) error {
						if gotOp == op && name == ref.path {
							return pathErr(op, name, syscall.EIO)
						}
						return nil
					})
				}
				res, err := Publish(context.Background(), o)
				if err == nil {
					t.Fatalf("Publish = %+v; a failed read of the %s must fail the publish", res, ref.name)
				}
				if !errors.Is(err, ErrScratchIO) {
					t.Fatalf("err = %v, want ErrScratchIO (the read failed with EIO)", err)
				}
				if errors.Is(err, ErrNotDescendant) {
					t.Fatalf("err = %v: an unreadable ref must not read as a descent refusal", err)
				}
				if res != (Result{}) {
					t.Fatalf("result = %+v, want the zero result of a pre-send failure", res)
				}
				sc.requireNoSend(t, co)
				requireReleased(t, s)
			})
		}
	}
}

// The latch ignores a vanished file (ENOENT is the normal answer of a probing caller), so only
// resolveExpected can catch an advertised ref that cannot be read back as absent. Without it the
// ancestry checks would run against nothing and the publish would reach the wire.
func TestPublishAdvertisedRefThatVanishesFailsClosedWithoutTheLatch(t *testing.T) {
	enoent := func(op, path string) func(*Scratch) {
		return func(s *Scratch) {
			s.setFaultHook(func(gotOp, name string) error {
				if gotOp == op && name == path {
					return pathErr(op, name, syscall.ENOENT)
				}
				return nil
			})
		}
	}
	for _, ref := range []struct{ name, path string }{
		{"branch ref", pubBranchRef},
		{"checkpoint ref", pubCheckpoint},
	} {
		for _, how := range []struct {
			name string
			arm  func(t *testing.T, s *Scratch, path string)
		}{
			{"deleted through the raw root", func(t *testing.T, s *Scratch, path string) {
				if err := os.Remove(filepath.Join(onlyReqDir(t, s), filepath.FromSlash(path))); err != nil {
					t.Fatalf("remove the fetched ref behind the store's back: %v", err)
				}
			}},
			{"ENOENT on stat", func(_ *testing.T, s *Scratch, path string) { enoent("stat", path)(s) }},
			{"ENOENT on open", func(_ *testing.T, s *Scratch, path string) { enoent("open", path)(s) }},
		} {
			t.Run(ref.name+"/"+how.name, func(t *testing.T) {
				sc := newPubScenario(t)
				s := newTestScratch(t)
				co := sc.f.countingOrigin(s.privPath)
				o := sc.opts(co.url, s)
				o.OnFetched = func(FetchReport) { how.arm(t, s, ref.path) }
				res, err := Publish(context.Background(), o)
				if err == nil {
					t.Fatalf("Publish = %+v; an advertised ref that cannot be read back must fail the publish", res)
				}
				if errors.Is(err, ErrScratchIO) || s.latchedReqs.Load() != 0 {
					t.Fatalf("err = %v, latched requests = %d; ENOENT must not latch, so only resolveExpected can have caught this",
						err, s.latchedReqs.Load())
				}
				if !strings.Contains(err.Error(), "read fetched ref "+ref.path) {
					t.Fatalf("err = %v, want it to name the fetched ref %s", err, ref.path)
				}
				sc.requireNoSend(t, co)
				requireReleased(t, s)
			})
		}
	}
}

// A ref origin did not advertise is absent by definition and is never read, so a name that
// would be an ENOTDIR (a file where a directory is needed) or any other read failure cannot
// matter.
func TestResolveExpectedNeverReadsARefThatWasNotAdvertised(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	defer r.release()
	store := newRequestStore(r)
	repo, err := git.Init(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	s.setFaultHook(func(string, string) error {
		reads++
		return pathErr("read", "x", syscall.EIO)
	})

	for _, name := range []string{"refs/remotes/origin/agent", "refs/remotes/origin/agent/issue-1", "refs/uzi-checkpoints/agent/issue-1"} {
		h, err := resolveExpected(repo, plumbing.ReferenceName(name), false)
		if err != nil || !h.IsZero() {
			t.Fatalf("resolveExpected(%s, not advertised) = %s, %v; want the zero hash and no error", name, h, err)
		}
	}
	if reads != 0 || r.latchErr() != nil {
		t.Fatalf("a ref that was not advertised touched the store: %d operations, latch %v", reads, r.latchErr())
	}
	if _, err := resolveExpected(repo, plumbing.ReferenceName("refs/remotes/origin/agent/issue-1"), true); err == nil {
		t.Fatal("an advertised ref that cannot be read must fail, ErrReferenceNotFound included")
	}
}

// A read go-git swallows (a failed probe of objects/info/alternates, which EncodedObject
// ignores) sets the latch while everything else keeps working. The call must still not go on:
// Publish stops before the wire with ErrScratchIO, and the Prepare functions return no result and
// release the request.
func TestLatchSetByASwallowedReadStopsPublishBeforeTheWire(t *testing.T) {
	sc := newPubScenario(t)
	s := newTestScratch(t)
	co := sc.f.countingOrigin(s.privPath)
	s.setFaultHook(func(op, name string) error {
		if op == "open" && name == "objects/info/alternates" {
			return pathErr(op, name, syscall.EIO)
		}
		return nil
	})
	res, err := Publish(context.Background(), sc.opts(co.url, s))
	if !errors.Is(err, ErrScratchIO) || res != (Result{}) {
		t.Fatalf("Publish = %+v, %v; want the zero result and ErrScratchIO", res, err)
	}
	sc.requireNoSend(t, co)
	if s.latchedReqs.Load() != 1 {
		t.Fatalf("latched requests = %d, want 1", s.latchedReqs.Load())
	}
	requireReleased(t, s)
}

func TestLatchSetByASwallowedReadReleasesThePrepareFunctions(t *testing.T) {
	swallowed := func(s *Scratch) {
		s.setFaultHook(func(op, name string) error {
			if op == "open" && name == "objects/info/alternates" {
				return pathErr(op, name, syscall.EIO)
			}
			return nil
		})
	}
	f := newPubFix(t)
	base := f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	tip := f.commit("held.txt", []byte("held\n"), "wip")
	pack := f.pack(tip, base)

	t.Run("held", func(t *testing.T) {
		s := newTestScratch(t)
		swallowed(s)
		p, err := PrepareHeldPack(context.Background(), HeldPackOptions{
			CloneURL: f.url(), RunID: uuid.New(), Generation: 1, Branch: "main", DefaultBranch: "main",
			Tip: tip, Pack: pack, Scratch: s,
		})
		if p != nil { // the assertion below fails on a result beside the error; do not strand its request behind that failure
			defer p.Close()
		}
		if p != nil || !errors.Is(err, ErrScratchIO) {
			t.Fatalf("PrepareHeldPack = %v, %v; want no result and ErrScratchIO", p, err)
		}
		requireReleased(t, s)
	})
	t.Run("terminal", func(t *testing.T) {
		s := newTestScratch(t)
		swallowed(s)
		p, err := PrepareTerminalPack(context.Background(), TerminalPackOptions{
			CloneURL: f.url(), RunID: uuid.New(), DefaultBranch: "main", Tip: tip, Pack: pack, Scratch: s,
		})
		if p != nil {
			defer p.Close()
		}
		if p != nil || !errors.Is(err, ErrScratchIO) {
			t.Fatalf("PrepareTerminalPack = %v, %v; want no result and ErrScratchIO", p, err)
		}
		requireReleased(t, s)
	})
}

// objectPath is the request-root-relative path of a loose object.
func objectPath(hash string) string { return "objects/" + hash[:2] + "/" + hash[2:] }

// After prepareFetchedPack returns, the Prepare functions keep reading the store: the terminal
// prior ref, the connectivity walk, and (inside prepareFetchedPack, after the apply) the ci-config
// tree guard. A disk error on any of those reads must come back marked ErrScratchIO, with no
// result and a released request. settle joins ErrScratchIO with the error the failed read
// produced, so the error can still match the definitive refusal that read would otherwise have
// been (ErrTerminalPriorMoved, ErrPackInvalid, ErrCIConfigGuard): a consumer has to test
// ErrScratchIO before any definitive sentinel, or it would store that refusal.
func TestPostPrepareDiskFaultsAreTransientNotDefinitive(t *testing.T) {
	// armAtApply arms fault the moment the worker pack has been applied: from then on the only
	// reads left are the ones under test.
	armAtApply := func(s *Scratch, fault func(op, name string) error) {
		armed := false
		s.setPhaseHook(func(_ *scratchRequest, phase string, after bool) {
			if phase == "apply" && after && !armed {
				armed = true
				s.setFaultHook(fault)
			}
		})
	}

	t.Run("terminal prior ref", func(t *testing.T) {
		for _, op := range []string{"stat", "open", "read"} {
			t.Run(op, func(t *testing.T) {
				f := newPubFix(t)
				base := f.commit("a.txt", []byte("base\n"), "base")
				f.pushMain()
				tip := f.commit("held.txt", []byte("held\n"), "wip")
				id := uuid.New()
				ref := TerminalRef(id)
				f.git("push", "origin", base+":"+ref)
				s := newTestScratch(t)
				o := TerminalPackOptions{
					CloneURL: f.url(), RunID: id, DefaultBranch: "main", Tip: tip, PriorTip: base,
					Pack: f.pack(tip, base), Scratch: s,
					OnFetched: func(FetchReport) {
						s.setFaultHook(func(gotOp, name string) error {
							if gotOp == op && name == ref {
								return pathErr(op, name, syscall.EIO)
							}
							return nil
						})
					},
				}
				p, err := PrepareTerminalPack(context.Background(), o)
				if p != nil {
					defer p.Close()
				}
				if p != nil || !errors.Is(err, ErrScratchIO) {
					t.Fatalf("PrepareTerminalPack = %v, %v; want no result and ErrScratchIO", p, err)
				}
				requireReleased(t, s)
			})
		}
	})

	t.Run("an object read inside the connectivity walk", func(t *testing.T) {
		f := newPubFix(t)
		base := f.commit("a.txt", []byte("base\n"), "base")
		f.pushMain()
		tip := f.commit("held.txt", []byte("held\n"), "wip")
		tree := objectPath(f.git("rev-parse", tip+"^{tree}"))
		s := newTestScratch(t)
		armAtApply(s, func(op, name string) error {
			if op == "open" && name == tree {
				return pathErr(op, name, syscall.EIO)
			}
			return nil
		})
		p, err := PrepareTerminalPack(context.Background(), TerminalPackOptions{
			CloneURL: f.url(), RunID: uuid.New(), DefaultBranch: "main", Tip: tip, Pack: f.pack(tip, base), Scratch: s,
		})
		if p != nil {
			defer p.Close()
		}
		if p != nil || !errors.Is(err, ErrScratchIO) {
			t.Fatalf("PrepareTerminalPack = %v, %v; want no result and ErrScratchIO (not %v)", p, err, ErrPackInvalid)
		}
		requireReleased(t, s)
	})

	t.Run("a tree read inside ciConfigTreeGuard", func(t *testing.T) {
		f := newPubFix(t)
		base := f.commit("a.txt", []byte("base\n"), "base")
		f.pushMain()
		tip := f.commit("held.txt", []byte("held\n"), "wip")
		tree := objectPath(f.git("rev-parse", tip+"^{tree}"))
		s := newTestScratch(t)
		armAtApply(s, func(op, name string) error {
			if op == "open" && name == tree {
				return pathErr(op, name, syscall.EIO)
			}
			return nil
		})
		p, err := PrepareHeldPack(context.Background(), HeldPackOptions{
			CloneURL: f.url(), RunID: uuid.New(), Generation: 1, Branch: "main", DefaultBranch: "main",
			Tip: tip, Pack: f.pack(tip, base), CIConfigGuard: true, CIConfigPaths: []string{".github/**"}, Scratch: s,
		})
		if p != nil {
			defer p.Close()
		}
		if p != nil || !errors.Is(err, ErrScratchIO) {
			t.Fatalf("PrepareHeldPack = %v, %v; want no result and ErrScratchIO (not a stored guard refusal)", p, err)
		}
		requireReleased(t, s)
	})
}

// The latch can fire after prepareFetchedPack has returned its request: the terminal walk reads the
// store once more, and a read go-git swallows there leaves the preparation looking like a success.
// The terminal preparation must turn that success into ErrScratchIO, hand nothing out and release
// the request it still holds. The base snapshot here has a parent origin did not send (it is
// shallow), so the walk's one lookup of that absent parent is the swallowed read: go-git answers
// "not found" for it and ignores the failure of its look through objects/info/alternates.
func TestTerminalLatchFiredAfterPrepareFetchedPackConvertsASuccess(t *testing.T) {
	f := newPubFix(t)
	f.commit("a.txt", []byte("one\n"), "base one")
	base := f.commit("b.txt", []byte("two\n"), "base two")
	f.pushMain()
	tip := f.commit("held.txt", []byte("held\n"), "wip")
	opts := func(s *Scratch) TerminalPackOptions {
		return TerminalPackOptions{CloneURL: f.url(), RunID: uuid.New(), DefaultBranch: "main", Tip: tip, Pack: f.pack(tip, base), Scratch: s}
	}

	t.Run("control: nothing fails and the walk succeeds", func(t *testing.T) {
		s := newTestScratch(t)
		p, err := PrepareTerminalPack(context.Background(), opts(s))
		if err != nil || p == nil {
			t.Fatalf("PrepareTerminalPack = %v, %v; want a prepared pack", p, err)
		}
		p.Close()
		requireReleased(t, s)
	})
	t.Run("the walk's swallowed read latches", func(t *testing.T) {
		s := newTestScratch(t)
		hits := 0
		armed := false
		s.setPhaseHook(func(_ *scratchRequest, phase string, after bool) {
			if phase == "apply" && after && !armed {
				armed = true
				s.setFaultHook(func(op, name string) error {
					if op == "open" && name == "objects/info/alternates" {
						hits++
						return pathErr(op, name, syscall.EIO)
					}
					return nil
				})
			}
		})
		p, err := PrepareTerminalPack(context.Background(), opts(s))
		if p != nil {
			defer p.Close()
		}
		if hits == 0 {
			t.Fatal("the walk never read objects/info/alternates, so nothing was latched and this test proves nothing")
		}
		if p != nil || !errors.Is(err, ErrScratchIO) {
			t.Fatalf("PrepareTerminalPack = %v, %v; want no result and ErrScratchIO for a success whose latch is set", p, err)
		}
		if s.latchedReqs.Load() != 1 {
			t.Fatalf("latched requests = %d, want 1", s.latchedReqs.Load())
		}
		requireReleased(t, s)
	})
}
