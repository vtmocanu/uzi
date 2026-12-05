package pushbroker

// Accounting: reservation before each write, both budgets under one mutex, reconciliation
// to walked st_blocks, and a charge that is never lowered except by verified cleanup.

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func TestScratchChargesChunksAndCreationUnits(t *testing.T) {
	s := newTestScratch(t)
	unit := s.unit
	r := mustBegin(t, s)
	fsys := r.fs()

	want := unit // begin reserves one allocation unit
	check := func(what string) {
		t.Helper()
		if got := r.charged(); got != want {
			t.Fatalf("after %s: charged() = %d, want %d", what, got, want)
		}
		if got := s.Used(); got != want {
			t.Fatalf("after %s: Used() = %d, want %d (one request, so the two counters agree)", what, got, want)
		}
	}
	check("begin")

	f, err := fsys.Create("a/b/c.bin")
	if err != nil {
		t.Fatal(err)
	}
	want += 3 * unit // directories a and a/b, then the file
	check("Create with two missing parents")

	data := randBytes(t, 2<<20+512)
	if n, err := f.Write(data); err != nil || n != len(data) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	want += int64(len(data))
	check("a 2 MiB + 512 B write (two full chunks and a tail)")

	again, err := fsys.OpenFile("a/b/c.bin", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Close()
	check("reopening an existing file with O_CREATE (nothing is created)")

	ro, err := fsys.Open("a/b/c.bin")
	if err != nil {
		t.Fatal(err)
	}
	_ = ro.Close()
	check("a read-only open")

	tmp, err := fsys.TempFile("a/b", "tmp_")
	if err != nil {
		t.Fatal(err)
	}
	_ = tmp.Close()
	want += unit
	check("TempFile in an existing directory")

	tmp2, err := fsys.TempFile("t/u", "tmp_")
	if err != nil {
		t.Fatal(err)
	}
	_ = tmp2.Close()
	want += 3 * unit
	check("TempFile in two missing directories")

	if err := fsys.Rename("a/b/c.bin", "m/n/moved.bin"); err != nil {
		t.Fatal(err)
	}
	want += 2 * unit // the file keeps its inode; only m and m/n are new
	check("Rename into two missing directories")

	if err := fsys.MkdirAll("p/q/r", 0o755); err != nil {
		t.Fatal(err)
	}
	want += 3 * unit
	check("MkdirAll of three directories")
	if err := fsys.MkdirAll("p/q/r", 0o755); err != nil {
		t.Fatal(err)
	}
	check("MkdirAll of existing directories")

	if err := fsys.Symlink("target", "s/link"); err != nil {
		t.Fatal(err)
	}
	want += 2 * unit
	check("Symlink with a missing parent")

	if err := r.reserve(1234); err != nil {
		t.Fatal(err)
	}
	want += 1234
	check("reserve(1234)")
	if err := r.reserveCreate(); err != nil {
		t.Fatal(err)
	}
	want += unit
	check("reserveCreate()")
	if err := r.reserve(0); err != nil {
		t.Fatal(err)
	}
	check("reserve(0)")

	// Removing files frees nothing: the charge is never lowered by the request.
	if err := fsys.Remove("m/n/moved.bin"); err != nil {
		t.Fatal(err)
	}
	check("Remove")

	r.release()
	requireClean(t, s)
}

func TestScratchRefusesOverBudgetWritesWithNothingWritten(t *testing.T) {
	t.Run("request budget", func(t *testing.T) {
		const mib = 1 << 20
		s := newTestScratch(t, func(c *ScratchConfig) {
			c.TotalBytes, c.RequestBytes = 64*mib, 16*mib
		})
		// Leave room for the begin unit, the file's unit and exactly 1 MiB of data.
		s.mu.Lock()
		s.reqBudget = 2*s.unit + mib
		s.mu.Unlock()
		r := mustBegin(t, s)
		f, err := r.fs().Create("f")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(s.privPath, r.name, "f")

		n, err := f.Write(randBytes(t, mib+1))
		if !errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("Write over the request budget = %v, want ErrScratchRequestBudget", err)
		}
		if errors.Is(err, ErrScratchExhausted) {
			t.Fatal("a per-request refusal must not read as process exhaustion")
		}
		if n != mib {
			t.Fatalf("Write reported %d bytes, want the 1 MiB chunk that fit", n)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() != mib {
			t.Fatalf("on disk: %v %v, want exactly the 1 MiB that was reserved (the refused chunk wrote nothing)", fi, err)
		}
		if n, err := f.Write([]byte{1}); n != 0 || !errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("a further write = %d, %v, want 0 and ErrScratchRequestBudget", n, err)
		}
		if fi, _ := os.Stat(path); fi.Size() != mib {
			t.Fatalf("a refused write must not change the file: size %d", fi.Size())
		}
		if got := r.charged(); got != s.reqBudget {
			t.Fatalf("charged() = %d, want it pinned at the request budget %d", got, s.reqBudget)
		}
		if !errors.Is(r.refusalErr(), ErrScratchRequestBudget) {
			t.Fatalf("refusalErr() = %v, want the budget refusal", r.refusalErr())
		}
		if r.latchErr() != nil {
			t.Fatalf("a budget refusal is not an I/O error: latched %v", r.latchErr())
		}
		if _, err := r.fs().Create("g"); !errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("creating a file over the request budget = %v, want ErrScratchRequestBudget", err)
		}
		if _, err := os.Lstat(filepath.Join(s.privPath, r.name, "g")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a refused creation must leave nothing on disk: %v", err)
		}
		r.release()
		requireClean(t, s)
	})

	t.Run("process total", func(t *testing.T) {
		const mib = 1 << 20
		s := newTestScratch(t, func(c *ScratchConfig) {
			c.TotalBytes, c.RequestBytes = 10*mib, 8*mib
		})
		unit := s.unit
		hog := mustBegin(t, s)
		if err := hog.reserve(6 * mib); err != nil {
			t.Fatal(err)
		}
		r := mustBegin(t, s)
		f, err := r.fs().Create("f")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(s.privPath, r.name, "f")
		// 10 MiB total, minus the hog's 6 MiB and three units (two begins and one file): 4 MiB - 3 units.
		n, err := f.Write(randBytes(t, 5*mib))
		if !errors.Is(err, ErrScratchExhausted) || errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("Write over the process total = %v, want ErrScratchExhausted only", err)
		}
		if n != 3*mib {
			t.Fatalf("Write reported %d bytes, want the three 1 MiB chunks that fit", n)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() != 3*mib {
			t.Fatalf("on disk: %v %v, want exactly 3 MiB", fi, err)
		}
		if got := s.Used(); got > s.totalBudget || got != 6*mib+3*unit+3*mib {
			t.Fatalf("Used() = %d, want the hog's 6 MiB, three units and the 3 MiB written (total %d)", got, s.totalBudget)
		}
		if !errors.Is(r.refusalErr(), ErrScratchExhausted) {
			t.Fatalf("refusalErr() = %v, want the exhaustion", r.refusalErr())
		}
		r.release()
		hog.release()
		requireClean(t, s)
	})
}

func TestScratchReserveAfterReleaseChangesNothing(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	r.release()
	if err := r.reserve(1 << 10); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("reserve after release = %v, want os.ErrClosed", err)
	}
	if err := r.reconcile(); err != nil {
		t.Fatalf("reconcile after release is a no-op: %v", err)
	}
	requireClean(t, s)
}

func TestScratchReconcileRaisesTheChargeToWalkedBlocks(t *testing.T) {
	s := newTestScratch(t)
	unit := s.unit
	r := mustBegin(t, s)
	dir := filepath.Join(s.privPath, r.name)

	if err := r.root.WriteFile("raw.bin", randBytes(t, 3<<20), 0o600); err != nil { // bypasses the counter
		t.Fatal(err)
	}
	if err := r.root.MkdirAll("nested/deeper", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.root.WriteFile("nested/deeper/inner.bin", randBytes(t, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	regular, err := r.walked(true)
	if err != nil {
		t.Fatal(err)
	}
	if want := physicalRegularBytes(t, dir); regular != want {
		t.Fatalf("walked(regularOnly) = %d, want the regular files' allocation %d", regular, want)
	}
	all, err := r.walked(false)
	if err != nil {
		t.Fatal(err)
	}
	if all <= regular {
		t.Fatalf("walked(false) = %d must also count the directories (regular files alone: %d)", all, regular)
	}
	if got := r.charged(); got != unit {
		t.Fatalf("the raw writes must not have charged anything: %d", got)
	}
	walked := physicalBytes(t, dir, true)
	if walked < 4<<20 {
		t.Fatalf("the raw file allocated only %d bytes", walked)
	}
	if err := r.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := r.charged(); got < walked {
		t.Fatalf("after reconcile charged() = %d, want at least the walked %d", got, walked)
	}
	if got := s.Used(); got != r.charged() {
		t.Fatalf("Used() = %d, charged() = %d: reconcile must move both counters together", got, r.charged())
	}
	atWalk := r.charged()
	if err := r.reconcile(); err != nil || r.charged() != atWalk {
		t.Fatalf("reconcile is idempotent: %v, %d -> %d", err, atWalk, r.charged())
	}
	if err := r.root.Remove("raw.bin"); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcile(); err != nil || r.charged() != atWalk || s.Used() != atWalk {
		t.Fatalf("the charge is never lowered by reconcile: %v, %d -> %d (used %d)", err, atWalk, r.charged(), s.Used())
	}
	r.release()
	requireClean(t, s)
}

func TestScratchReconcileWalkFailureChargesTheFullRequestBudget(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	if err := r.reserve(4096); err != nil {
		t.Fatal(err)
	}
	s.mutateOps(func(o *scratchOps) {
		o.walkRequest = func(*os.Root, bool) (int64, error) { return 0, syscall.EIO }
	})
	err := r.reconcile()
	if !errors.Is(err, ErrScratchIO) {
		t.Fatalf("a failed reconciliation walk = %v, want ErrScratchIO", err)
	}
	if got := r.charged(); got != s.reqBudget {
		t.Fatalf("charged() = %d, want the full request budget %d", got, s.reqBudget)
	}
	if got := s.Used(); got != s.reqBudget {
		t.Fatalf("Used() = %d, want the process counter raised with it, %d", got, s.reqBudget)
	}
	if again := r.reconcile(); !errors.Is(again, ErrScratchIO) || r.charged() != s.reqBudget {
		t.Fatalf("a repeated failure keeps the charge at the budget: %v %d", again, r.charged())
	}
	s.mutateOps(func(o *scratchOps) { o.walkRequest = realOps.walkRequest })
	r.release()
	requireClean(t, s)
}

func TestScratchConcurrentRequestsLeaveNothingCharged(t *testing.T) {
	s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 512<<20, 64<<20 })
	const workers, rounds = 8, 6
	var wg sync.WaitGroup
	errs := make(chan error, workers*rounds)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := make([]byte, 300<<10)
			for range rounds {
				r, err := s.begin()
				if err != nil {
					errs <- err
					return
				}
				f, err := r.fs().Create("objects/pack/f.bin")
				if err == nil {
					_, err = f.Write(payload)
				}
				if err == nil {
					err = r.reconcile()
				}
				r.release()
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	requireClean(t, s)
}
