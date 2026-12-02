package pushbroker

// Release, begin-cleanup and the retry list. Each test drives retryOnce directly on its own
// Scratch with a per-instance seam and ends with Used() == 0 and no req-*.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var (
	errSeam = syscall.EIO
	// realOps are the unmodified private-root operations a test restores after a fault.
	realOps = realScratchOps()
)

func TestScratchReleaseClosesEveryHandle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/self/fd")
	}
	s := newTestScratch(t)
	r := mustBegin(t, s)
	dir := filepath.Join(s.privPath, r.name)

	fsys := r.fs()
	f1, err := fsys.Create("objects/pack/one")
	if err != nil {
		t.Fatal(err)
	}
	f2, err := fsys.Create("two")
	if err != nil {
		t.Fatal(err)
	}
	f3, err := fsys.TempFile("objects/pack", "tmp_")
	if err != nil {
		t.Fatal(err)
	}
	closed, err := fsys.Create("closed-by-the-caller")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	ch1, err := fsys.Chroot("objects")
	if err != nil {
		t.Fatal(err)
	}
	ch2, err := fsys.Chroot("objects/pack")
	if err != nil {
		t.Fatal(err)
	}
	chFile, err := ch2.Open("one")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _ = f1, f3, ch1, ch2

	before, ok := fdsUnder(t, dir)
	if !ok {
		t.Skip("no /proc/self/fd")
	}
	// The request root, two Chroot roots and four open files: if the check could not see any
	// descriptor, a passing run would prove nothing.
	if len(before) < 7 {
		t.Fatalf("expected at least 7 descriptors under the request directory before release, saw %d: %v", len(before), before)
	}

	var closerSawOpenFile bool
	var storageClosed atomic.Bool
	r.onRelease(closerFunc(func() error {
		// The storage closes first: no tracked file may have been closed yet.
		closerSawOpenFile = !f2.(*scratchFile).closed.Load() && !chFile.(*scratchFile).closed.Load()
		storageClosed.Store(true)
		return nil
	}))
	usedBefore := s.Used()
	r.release()

	if !storageClosed.Load() || !closerSawOpenFile {
		t.Fatalf("release must close the storage first: closed=%v sawOpenFiles=%v", storageClosed.Load(), closerSawOpenFile)
	}
	after, _ := fdsUnder(t, dir)
	if len(after) != 0 {
		t.Fatalf("descriptors under the request directory remain after release: %v", after)
	}
	if usedBefore == 0 {
		t.Fatal("test setup: the request held nothing")
	}
	requireClean(t, s)

	// Idempotent, and a closer registered after release is closed at once.
	r.release()
	var late atomic.Bool
	r.onRelease(closerFunc(func() error { late.Store(true); return nil }))
	if !late.Load() {
		t.Fatal("onRelease after release must close at once")
	}
	if _, err := fsys.Open("two"); err == nil {
		t.Fatal("the filesystem must refuse use after release")
	}
	if _, err := fsys.Chroot("objects"); err == nil {
		t.Fatal("Chroot after release must fail")
	}
	requireClean(t, s)
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func TestScratchCleanupHookRunsInsideReleaseBeforeRemoval(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	dir := filepath.Join(s.privPath, r.name)
	var sawDir, sawCharge bool
	hits := 0
	s.SetCleanupHook(func() {
		hits++
		_, err := os.Lstat(dir)
		sawDir = err == nil
		sawCharge = s.Used() != 0
	})
	r.release()
	r.release()
	if hits != 1 || !sawDir || !sawCharge {
		t.Fatalf("hook: hits=%d dirStillThere=%v chargeStillHeld=%v, want 1 call before removal", hits, sawDir, sawCharge)
	}
	s.SetCleanupHook(nil)
	r2 := mustBegin(t, s)
	r2.release()
	if hits != 1 {
		t.Fatal("a nil hook is inert")
	}
	requireClean(t, s)
}

// TestScratchBeginOpenAndCleanupBothFail pins the begin-cleanup retry list: the reservation
// stays charged and listed until a real, verified removal.
func TestScratchBeginOpenAndCleanupBothFail(t *testing.T) {
	logs := captureLogs(t)
	s := newTestScratch(t)
	unit := s.unit
	s.mutateOps(func(o *scratchOps) {
		o.openRoot = func(*os.Root, string) (*os.Root, error) { return nil, errSeam }
		o.remove = func(*os.Root, string) error { return errSeam }
	})
	r, err := s.begin()
	if !errors.Is(err, ErrScratchIO) || r != nil {
		t.Fatalf("begin with a failing open = %v, %v, want ErrScratchIO and no request", r, err)
	}
	if got := s.Used(); got != unit {
		t.Fatalf("a begin that could not clean up keeps its reservation: Used() = %d, want %d", got, unit)
	}
	if s.retryLen() != 1 {
		t.Fatalf("the begin entry must be listed: %d", s.retryLen())
	}
	if len(reqDirs(t, s)) != 1 {
		t.Fatalf("the directory must still exist: %v", reqDirs(t, s))
	}
	if logs.count("level=ERROR", "could not be verified", "kind=begin") != 1 {
		t.Fatalf("an ERROR must be logged for the failed begin cleanup, once")
	}

	// A retry whose Remove fails keeps both.
	s.retryOnce()
	if s.Used() != unit || s.retryLen() != 1 || len(reqDirs(t, s)) != 1 {
		t.Fatalf("a failed retry must change nothing: used=%d entries=%d dirs=%v", s.Used(), s.retryLen(), reqDirs(t, s))
	}
	if logs.count("level=ERROR", "could not be verified") != 1 {
		t.Fatalf("the ERROR is logged once per entry, not on every retry: %d", logs.count("level=ERROR", "could not be verified"))
	}

	// A retry whose Remove reports success while the entry remains keeps both.
	s.mutateOps(func(o *scratchOps) { o.remove = func(*os.Root, string) error { return nil } })
	s.retryOnce()
	if s.Used() != unit || s.retryLen() != 1 || len(reqDirs(t, s)) != 1 {
		t.Fatalf("a Remove that lies must not drop the charge: used=%d entries=%d dirs=%v", s.Used(), s.retryLen(), reqDirs(t, s))
	}

	// A real removal drops the charge to 0 and empties the list.
	s.mutateOps(func(o *scratchOps) { o.remove = realOps.remove })
	s.retryOnce()
	requireClean(t, s)
}

func TestScratchBeginImmediateRemoveThatLiesStaysCharged(t *testing.T) {
	s := newTestScratch(t)
	unit := s.unit
	s.mutateOps(func(o *scratchOps) {
		o.openRoot = func(*os.Root, string) (*os.Root, error) { return nil, errSeam }
		o.remove = func(*os.Root, string) error { return nil } // reports success, removes nothing
	})
	if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
		t.Fatalf("begin = %v, want ErrScratchIO", err)
	}
	if s.Used() != unit || s.retryLen() != 1 || len(reqDirs(t, s)) != 1 {
		t.Fatalf("an immediate Remove that reports success while the directory remains must stay charged and listed: used=%d entries=%d dirs=%v",
			s.Used(), s.retryLen(), reqDirs(t, s))
	}
	s.mutateOps(func(o *scratchOps) { o.remove = realOps.remove })
	s.retryOnce()
	requireClean(t, s)
}

func TestScratchBeginOpenFailsButImmediateCleanupSucceeds(t *testing.T) {
	s := newTestScratch(t)
	s.mutateOps(func(o *scratchOps) {
		o.openRoot = func(*os.Root, string) (*os.Root, error) { return nil, errSeam }
	})
	if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
		t.Fatalf("begin = %v, want ErrScratchIO", err)
	}
	requireClean(t, s) // no directory, no charge, nothing queued
}

func TestScratchBeginIdentityMismatchIsCleanedUp(t *testing.T) {
	s := newTestScratch(t)
	// The opened root is not the directory Lstat saw: begin must close it and clean up.
	other := t.TempDir()
	s.mutateOps(func(o *scratchOps) {
		o.openRoot = func(*os.Root, string) (*os.Root, error) { return os.OpenRoot(other) }
	})
	if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
		t.Fatalf("begin = %v, want ErrScratchIO", err)
	}
	requireClean(t, s)
	if entries, _ := os.ReadDir(other); len(entries) != 0 {
		t.Fatalf("nothing may be written to the mismatched directory: %v", entries)
	}
}

func TestScratchBeginMkdirFailures(t *testing.T) {
	t.Run("EEXIST removes nothing and releases the reservation", func(t *testing.T) {
		s := newTestScratch(t)
		var created string
		s.mutateOps(func(o *scratchOps) {
			o.mkdir = func(r *os.Root, name string, perm os.FileMode) error {
				// Someone else's directory already sits at the name.
				if err := r.Mkdir(name, perm); err != nil {
					return err
				}
				created = name
				return &fs.PathError{Op: "mkdirat", Path: name, Err: syscall.EEXIST}
			}
		})
		if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
			t.Fatalf("begin = %v, want ErrScratchIO", err)
		}
		if s.Used() != 0 || s.retryLen() != 0 {
			t.Fatalf("EEXIST created nothing, so nothing stays charged or queued: used=%d entries=%d", s.Used(), s.retryLen())
		}
		if _, err := os.Lstat(filepath.Join(s.privPath, created)); err != nil {
			t.Fatalf("the directory that was already there must not be removed: %v", err)
		}
		if err := os.Remove(filepath.Join(s.privPath, created)); err != nil {
			t.Fatal(err)
		}
		requireClean(t, s)
	})
	t.Run("ENOSPC answers exhaustion", func(t *testing.T) {
		s := newTestScratch(t)
		s.mutateOps(func(o *scratchOps) {
			o.mkdir = func(*os.Root, string, os.FileMode) error { return syscall.ENOSPC }
		})
		if _, err := s.begin(); !errors.Is(err, ErrScratchExhausted) {
			t.Fatalf("begin = %v, want ErrScratchExhausted", err)
		}
		requireClean(t, s)
	})
	t.Run("another failure goes through removeVerified and answers I/O", func(t *testing.T) {
		s := newTestScratch(t)
		s.mutateOps(func(o *scratchOps) {
			o.mkdir = func(*os.Root, string, os.FileMode) error { return syscall.EACCES }
		})
		if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
			t.Fatalf("begin = %v, want ErrScratchIO", err)
		}
		requireClean(t, s)
	})
	t.Run("Mkdir fails but the directory exists: removed under an adopted identity", func(t *testing.T) {
		s := newTestScratch(t)
		s.mutateOps(func(o *scratchOps) {
			o.mkdir = func(r *os.Root, name string, perm os.FileMode) error {
				_ = r.Mkdir(name, perm)
				return syscall.EIO
			}
		})
		if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
			t.Fatalf("begin = %v, want ErrScratchIO", err)
		}
		requireClean(t, s)
	})
}

// TestScratchRemoveSucceedsButTheVerifyingLstatFails is the control for "subtracting before
// removeVerified's final Lstat" and for "treating not-exist as a failure".
func TestScratchRemoveSucceedsButTheVerifyingLstatFails(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	f, err := r.fs().Create("objects/x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(randBytes(t, 64<<10)); err != nil {
		t.Fatal(err)
	}
	held := r.charged()

	var calls atomic.Int32
	s.mutateOps(func(o *scratchOps) {
		o.lstat = func(root *os.Root, name string) (os.FileInfo, error) {
			// Call 1 is the identity check, call 2 the final verification.
			if calls.Add(1) == 2 {
				return nil, errSeam
			}
			return root.Lstat(name)
		}
	})
	r.release()
	if len(reqDirs(t, s)) != 0 {
		t.Fatalf("the removal itself succeeded: %v", reqDirs(t, s))
	}
	if got := s.Used(); got != held {
		t.Fatalf("an unverified removal keeps the exact charge: Used() = %d, want %d", got, held)
	}
	if s.retryLen() != 1 {
		t.Fatalf("the request must be queued: %d", s.retryLen())
	}

	// The next tick sees not-exist, which is a verified removal.
	s.mutateOps(func(o *scratchOps) { o.lstat = realOps.lstat })
	s.retryOnce()
	requireClean(t, s)
}

func TestScratchNoIdentityEntriesAreAdoptedOnlyWhenARealDirectory(t *testing.T) {
	logs := captureLogs(t)
	s := newTestScratch(t)
	unit := s.unit
	enqueue := func(name string) *retryEntry {
		e := &retryEntry{kind: kindBegin, req: name, charge: unit}
		s.mu.Lock()
		s.used += unit
		s.enqueueLocked(e)
		s.mu.Unlock()
		return e
	}

	t.Run("a real directory is adopted and removed", func(t *testing.T) {
		name := "req-" + hex32
		if err := os.Mkdir(filepath.Join(s.privPath, name), 0o700); err != nil {
			t.Fatal(err)
		}
		e := enqueue(name)
		s.retryOnce()
		if s.Used() != 0 || s.retryLen() != 0 {
			t.Fatalf("an adopted directory is removed and its charge dropped: used=%d entries=%d", s.Used(), s.retryLen())
		}
		if !e.hasID {
			t.Fatal("the adopted identity must be stored in the entry")
		}
	})

	t.Run("a file at the name survives and stays charged", func(t *testing.T) {
		name := "req-aaaaaaaabbbbbbbbccccccccdddddddd"
		path := filepath.Join(s.privPath, name)
		mustWrite(t, path, []byte("not a directory"))
		enqueue(name)
		for range 3 {
			s.retryOnce()
		}
		if s.Used() != unit || s.retryLen() != 1 {
			t.Fatalf("a file is never removed: used=%d entries=%d", s.Used(), s.retryLen())
		}
		if b, err := readFile(path); err != nil || string(b) != "not a directory" {
			t.Fatalf("the file was touched: %q %v", b, err)
		}
		if n := logs.count("level=ERROR", "could not be verified"); n != 1 {
			t.Fatalf("one ERROR per stuck entry, however many retries: %d", n)
		}
		// Once the thing is gone the next tick verifies removal.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		s.retryOnce()
		if s.Used() != 0 || s.retryLen() != 0 {
			t.Fatalf("not-exist is a verified removal: used=%d entries=%d", s.Used(), s.retryLen())
		}
	})

	t.Run("a symlink at the name survives and its target is untouched", func(t *testing.T) {
		outside := t.TempDir()
		mustWrite(t, filepath.Join(outside, "sentinel"), []byte("keep"))
		name := "req-11111111222222223333333344444444"
		path := filepath.Join(s.privPath, name)
		mustSymlink(t, outside, path)
		enqueue(name)
		s.retryOnce()
		if s.Used() != unit || s.retryLen() != 1 {
			t.Fatalf("a symlink is never removed: used=%d entries=%d", s.Used(), s.retryLen())
		}
		if b, err := readFile(filepath.Join(outside, "sentinel")); err != nil || string(b) != "keep" {
			t.Fatalf("the symlink target was touched: %q %v", b, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		s.retryOnce()
	})
	requireClean(t, s)
}

// TestScratchBeginEntryWithADifferentIdentityIsNotRemoved pins removeVerified's identity gate
// for the kind that has no second one: a begin entry is never emptied, so only the gate in
// step 1 stands between a swapped-in EMPTY directory and a Remove.
func TestScratchBeginEntryWithADifferentIdentityIsNotRemoved(t *testing.T) {
	s := newTestScratch(t)
	unit := s.unit
	name := "req-" + hex32
	path := filepath.Join(s.privPath, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := fileIDOf(fi)
	if !ok {
		t.Skip("no file identity on this platform")
	}
	// Keep the original alive under another name so its inode number cannot be reused.
	moved := path + ".moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.used += unit
	s.enqueueLocked(&retryEntry{kind: kindBegin, req: name, id: id, hasID: true, charge: unit})
	s.mu.Unlock()

	s.retryOnce()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the replacement directory must never be removed: %v", err)
	}
	if s.Used() != unit || s.retryLen() != 1 {
		t.Fatalf("an identity mismatch keeps the charge and the entry: used=%d entries=%d", s.Used(), s.retryLen())
	}

	// The real one comes back: now removal is verified.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, path); err != nil {
		t.Fatal(err)
	}
	s.retryOnce()
	requireClean(t, s)
}

// TestScratchSwappedRequestEntryLeavesTheReplacementUntouched pins the SameFile gate.
func TestScratchSwappedRequestEntryLeavesTheReplacementUntouched(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, path, outside string)
	}{
		{"a different directory", func(t *testing.T, path, _ string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(path, "precious"), []byte("keep"))
		}},
		{"a symlink to a directory", func(t *testing.T, path, outside string) {
			mustSymlink(t, outside, path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScratch(t)
			r := mustBegin(t, s)
			if f, err := r.fs().Create("objects/x"); err != nil {
				t.Fatal(err)
			} else if _, err := f.Write(randBytes(t, 32<<10)); err != nil {
				t.Fatal(err)
			}
			held := r.charged()
			path := filepath.Join(s.privPath, r.name)
			moved := path + ".moved"
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			mustWrite(t, filepath.Join(outside, "sentinel"), []byte("keep"))
			tc.replace(t, path, outside)

			r.release()
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("the replacement must survive release: %v", err)
			}
			if b, err := readFile(filepath.Join(path, "precious")); tc.name == "a different directory" && (err != nil || string(b) != "keep") {
				t.Fatalf("the replacement's content was touched: %q %v", b, err)
			}
			if b, err := readFile(filepath.Join(outside, "sentinel")); err != nil || string(b) != "keep" {
				t.Fatalf("the symlink target's content was touched: %q %v", b, err)
			}
			if got := s.Used(); got != held {
				t.Fatalf("the charge stays in place: Used() = %d, want %d", got, held)
			}
			if s.retryLen() != 1 {
				t.Fatalf("the request must be queued: %d", s.retryLen())
			}
			s.retryOnce()
			if s.Used() != held || s.retryLen() != 1 {
				t.Fatalf("a retry must not remove the replacement either: used=%d entries=%d", s.Used(), s.retryLen())
			}

			// The operator clears the replacement; the next tick verifies removal.
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			s.retryOnce()
			if err := os.RemoveAll(moved); err != nil {
				t.Fatal(err)
			}
			requireClean(t, s)
		})
	}
}

// TestScratchEmptyingRefusesARootThatIsNotTheRecordedDirectory pins the second gate: a swap
// that lands between the identity check and the emptying step's own OpenRoot must not get the
// replacement emptied.
func TestScratchEmptyingRefusesARootThatIsNotTheRecordedDirectory(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	if f, err := r.fs().Create("objects/x"); err != nil {
		t.Fatal(err)
	} else if _, err := f.Write(randBytes(t, 8<<10)); err != nil {
		t.Fatal(err)
	}
	held := r.charged()
	path := filepath.Join(s.privPath, r.name)
	moved := path + ".moved"
	s.mutateOps(func(o *scratchOps) {
		o.openRoot = func(root *os.Root, name string) (*os.Root, error) {
			// The attacker wins the race right before the open.
			if err := os.Rename(path, moved); err != nil {
				t.Errorf("swap: %v", err)
			} else if err := os.Mkdir(path, 0o700); err != nil {
				t.Errorf("swap: %v", err)
			} else if err := os.WriteFile(filepath.Join(path, "precious"), []byte("keep"), 0o600); err != nil {
				t.Errorf("swap: %v", err)
			}
			return root.OpenRoot(name)
		}
	})
	r.release()
	if b, err := readFile(filepath.Join(path, "precious")); err != nil || string(b) != "keep" {
		t.Fatalf("the replacement must not be emptied: %q %v", b, err)
	}
	if got := s.Used(); got != held || s.retryLen() != 1 {
		t.Fatalf("a refused emptying keeps the charge and the entry: used=%d (want %d) entries=%d", got, held, s.retryLen())
	}
	s.mutateOps(func(o *scratchOps) { o.openRoot = realOps.openRoot })
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	s.retryOnce()
	if err := os.RemoveAll(moved); err != nil {
		t.Fatal(err)
	}
	requireClean(t, s)
}

func TestScratchReleaseTreatsAnAlreadyRemovedDirectoryAsVerified(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	if err := os.RemoveAll(filepath.Join(s.privPath, r.name)); err != nil {
		t.Fatal(err)
	}
	r.release()
	requireClean(t, s)
}

func TestScratchReleaseEmptiesAndRemovesANonEmptyTree(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	for _, n := range []string{"objects/ab/1", "objects/ab/2", "objects/cd/3", "refs/heads/x", "top"} {
		f, err := r.fs().Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	r.release()
	requireClean(t, s)
}

func TestScratchFailedReleaseThenRetryReturnsUsedExactly(t *testing.T) {
	s := newTestScratch(t)
	expectLeftovers(s) // the bystander below never finishes on s: a fresh boot reclaims its directory
	bystander := mustBegin(t, s)
	if err := bystander.reserve(1 << 20); err != nil {
		t.Fatal(err)
	}
	pre := s.Used()

	r := mustBegin(t, s)
	if f, err := r.fs().Create("objects/x"); err != nil {
		t.Fatal(err)
	} else if _, err := f.Write(randBytes(t, 3<<20)); err != nil {
		t.Fatal(err)
	}
	held := r.charged()
	if held <= s.unit {
		t.Fatalf("test setup: the request must hold more than one unit, has %d", held)
	}

	s.mutateOps(func(o *scratchOps) { o.remove = func(*os.Root, string) error { return errSeam } })
	r.release()
	if got := s.Used(); got != pre+held {
		t.Fatalf("a failed release keeps the exact charge: Used() = %d, want %d", got, pre+held)
	}
	if s.retryLen() != 1 {
		t.Fatalf("entries = %d, want 1", s.retryLen())
	}
	r.release() // a second release is a no-op
	if got := s.Used(); got != pre+held || s.retryLen() != 1 {
		t.Fatalf("a second release must change nothing: used=%d entries=%d", got, s.retryLen())
	}

	// A concurrent second retry, held in step 4 by the barrier, subtracts nothing.
	s.mutateOps(func(o *scratchOps) { o.remove = realOps.remove })
	entered := make(chan struct{})
	block := make(chan struct{})
	var barrierCalls atomic.Int32
	s.mutateOps(func(o *scratchOps) {
		o.barrier = func() {
			if barrierCalls.Add(1) == 1 {
				close(entered)
				<-block
			}
		}
	})
	first := make(chan struct{})
	go func() {
		defer close(first)
		s.retryOnce()
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first retry never reached the barrier")
	}
	s.retryOnce() // the second retry runs to completion while the first waits
	if got := s.Used(); got != pre {
		t.Fatalf("after the second retry Used() = %d, want exactly the pre-request %d", got, pre)
	}
	close(block)
	select {
	case <-first:
	case <-time.After(10 * time.Second):
		t.Fatal("the first retry never finished")
	}
	if got := s.Used(); got != pre {
		t.Fatalf("the retry that lost the race subtracted again: Used() = %d, want %d", got, pre)
	}
	if s.retryLen() != 0 {
		t.Fatalf("entries = %d, want 0", s.retryLen())
	}

	// Neither a further release nor a Close subtracts anything.
	r.release()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.Used(); got != pre {
		t.Fatalf("a late release or Close changed Used(): %d, want %d", got, pre)
	}

	// The bystander never finished: a fresh boot reclaims it and ends clean.
	fresh, err := NewScratch(ScratchConfig{
		Dir: filepath.Dir(s.privPath), TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	requireClean(t, fresh)
}

func TestScratchLoopDrainsTheRetryListOnANonDegradedBootAndCloseStopsIt(t *testing.T) {
	s := newTestScratch(t, func(c *ScratchConfig) { c.RetryInterval = 5 * time.Millisecond })
	if s.Degraded() {
		t.Fatal("test setup: boot must not be degraded")
	}
	var removes atomic.Int32
	s.mutateOps(func(o *scratchOps) {
		o.openRoot = func(*os.Root, string) (*os.Root, error) { return nil, errSeam }
		o.remove = func(*os.Root, string) error { removes.Add(1); return errSeam }
	})
	if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
		t.Fatalf("begin = %v", err)
	}
	waitFor(t, "the loop to retry a failing cleanup", func() bool { return removes.Load() >= 3 })
	if s.retryLen() != 1 {
		t.Fatalf("a failing retry keeps the entry: %d", s.retryLen())
	}

	// Lift the fault: the running loop, with no retryOnce from the test, drains the list.
	s.mutateOps(func(o *scratchOps) { o.remove = realOps.remove })
	waitFor(t, "the loop to drain the retry list", func() bool { return s.retryLen() == 0 })
	requireClean(t, s)

	// Close stops the loop: a new entry is no longer retried.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.loopDone:
	default:
		t.Fatal("Close must stop the loop")
	}
	var after atomic.Int32
	s.mutateOps(func(o *scratchOps) {
		o.lstat = func(root *os.Root, name string) (os.FileInfo, error) { after.Add(1); return root.Lstat(name) }
	})
	s.mu.Lock()
	s.enqueueLocked(&retryEntry{kind: kindBegin, req: "req-" + hex32, charge: 0})
	s.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	if after.Load() != 0 {
		t.Fatal("a closed Scratch must not keep ticking")
	}
	s.mu.Lock()
	clear(s.retry)
	s.mu.Unlock()
}

func TestScratchCleanupNeverLeavesThePrivateRoot(t *testing.T) {
	// Entries are only ever created by the broker, but even a hostile-looking name resolves
	// through the root handle, which refuses to leave it.
	s := newTestScratch(t)
	sibling := filepath.Join(filepath.Dir(s.privPath), "escape-target")
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sibling, "keep"), []byte("keep"))
	s.mu.Lock()
	s.enqueueLocked(&retryEntry{kind: kindBegin, req: "../escape-target"})
	s.mu.Unlock()
	s.retryOnce()
	if _, err := os.Stat(filepath.Join(sibling, "keep")); err != nil {
		t.Fatalf("a name that leaves the private root must never be removed: %v", err)
	}
	if s.retryLen() != 1 {
		t.Fatalf("the unremovable entry stays listed: %d", s.retryLen())
	}
	s.mu.Lock()
	clear(s.retry)
	s.mu.Unlock()
	requireClean(t, s)
}
