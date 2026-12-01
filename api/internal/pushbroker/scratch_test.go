package pushbroker

// Boot, reclaim, probe, degraded mode and the process default of the broker scratch.
// Every test owns its Scratch on its own t.TempDir() base.

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const hex32 = "0123456789abcdef0123456789abcdef"

// newTestScratch boots a Scratch on a fresh temporary base. The loop ticks hourly unless a
// test shortens RetryInterval, so it never runs behind a test's back.
func newTestScratch(t *testing.T, mut ...func(*ScratchConfig)) *Scratch {
	t.Helper()
	cfg := ScratchConfig{Dir: t.TempDir(), TotalBytes: 256 << 20, RequestBytes: 128 << 20, RetryInterval: time.Hour}
	for _, m := range mut {
		m(&cfg)
	}
	s, err := NewScratch(cfg)
	if err != nil {
		t.Fatalf("NewScratch: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// reqDirs lists the req-* entries on disk under the scratch's private root.
func reqDirs(t testing.TB, s *Scratch) []string {
	t.Helper()
	entries, err := os.ReadDir(s.privPath)
	if err != nil {
		t.Fatalf("list private root: %v", err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), scratchReqPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// requireClean is how every test ends: nothing charged, nothing queued, nothing left on disk.
func requireClean(t testing.TB, s *Scratch) {
	t.Helper()
	if got := s.Used(); got != 0 {
		t.Errorf("Used() = %d at the end of the test, want 0", got)
	}
	if got := s.retryLen(); got != 0 {
		t.Errorf("retry list holds %d entries at the end of the test, want 0", got)
	}
	if left := reqDirs(t, s); len(left) != 0 {
		t.Errorf("req-* entries remain: %v", left)
	}
}

func mustBegin(t testing.TB, s *Scratch) *scratchRequest {
	t.Helper()
	r, err := s.begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	return r
}

// physicalBytes measures allocation the way an outsider would: lstat each entry under path
// and sum st_blocks*512, the root itself included when includeRoot. It shares no code with the
// scratch's own walk.
func physicalBytes(t testing.TB, path string, includeRoot bool) int64 {
	t.Helper()
	var sum int64
	err := filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == path && !includeRoot {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			t.Skip("no st_blocks on this platform")
		}
		sum += st.Blocks * 512
		return nil
	})
	if err != nil {
		t.Fatalf("physicalBytes(%s): %v", path, err)
	}
	return sum
}

// fdsUnder lists this process's open descriptors whose target lies under dir. ok is false
// where /proc/self/fd is unavailable.
func fdsUnder(t testing.TB, dir string) (fds []string, ok bool) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return nil, false
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		// A directory that was removed while a descriptor on it stays open reads as
		// "<dir> (deleted)", so that spelling counts too.
		if target == dir || strings.HasPrefix(target, dir+string(filepath.Separator)) || strings.HasPrefix(target, dir+" (deleted)") {
			fds = append(fds, target)
		}
	}
	return fds, true
}

// physicalRegularBytes is physicalBytes restricted to regular files, so directory blocks do
// not count.
func physicalRegularBytes(t testing.TB, path string) int64 {
	t.Helper()
	var sum int64
	err := filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && fi.Mode().IsRegular() {
			sum += st.Blocks * 512
		}
		return nil
	})
	if err != nil {
		t.Fatalf("physicalRegularBytes(%s): %v", path, err)
	}
	return sum
}

func randBytes(t testing.TB, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

// logCapture collects slog output for a test.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// count returns the number of captured lines containing every part.
func (l *logCapture) count(parts ...string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range strings.Split(l.buf.String(), "\n") {
		match := line != ""
		for _, p := range parts {
			if !strings.Contains(line, p) {
				match = false
			}
		}
		if match {
			n++
		}
	}
	return n
}

func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	lc := &logCapture{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lc, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return lc
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestScratchBootCreatesPrivateRootAndMeasuresUnit(t *testing.T) {
	s := newTestScratch(t)
	fi, err := os.Lstat(s.privPath)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("private root mode = %v, want a directory with no group/other bits", fi.Mode())
	}
	if filepath.Base(s.privPath) != "uzi-pushbroker" {
		t.Fatalf("private root = %q, want a uzi-pushbroker directory", s.privPath)
	}
	if s.unit < 4096 || s.unit%512 != 0 {
		t.Fatalf("allocation unit = %d, want a multiple of 512 and at least 4096", s.unit)
	}
	if _, err := os.Lstat(filepath.Join(s.privPath, ".alloc-probe")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the allocation probe must be gone after boot, Lstat err = %v", err)
	}
	if s.Used() != 0 || s.Degraded() {
		t.Fatalf("a fresh root must boot with nothing charged: used=%d degraded=%v", s.Used(), s.Degraded())
	}
	requireClean(t, s)
}

func TestScratchBootOnSetgidBase(t *testing.T) {
	base := t.TempDir()
	mustChmod(t, base, 0o700|os.ModeSetgid)
	s, err := NewScratch(ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour})
	if err != nil {
		t.Fatalf("a setgid base must boot: %v", err)
	}
	defer func() { _ = s.Close() }()
	r := mustBegin(t, s)
	r.release()
	requireClean(t, s)
}

func TestScratchBootRefusesBadConfigurationAndRoots(t *testing.T) {
	good := func(dir string) ScratchConfig {
		return ScratchConfig{Dir: dir, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour}
	}
	t.Run("request budget above the total", func(t *testing.T) {
		cfg := good(t.TempDir())
		cfg.RequestBytes = cfg.TotalBytes + 1
		if _, err := NewScratch(cfg); err == nil {
			t.Fatal("a per-request budget above the total must refuse boot")
		}
	})
	t.Run("non-positive budgets", func(t *testing.T) {
		for _, f := range []func(*ScratchConfig){
			func(c *ScratchConfig) { c.TotalBytes = 0 },
			func(c *ScratchConfig) { c.RequestBytes = 0 },
			func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = -1, -1 },
		} {
			cfg := good(t.TempDir())
			f(&cfg)
			if _, err := NewScratch(cfg); err == nil {
				t.Fatalf("budgets %d/%d must refuse boot", cfg.TotalBytes, cfg.RequestBytes)
			}
		}
	})
	t.Run("empty and dotdot directories", func(t *testing.T) {
		if _, err := NewScratch(good("")); err == nil {
			t.Fatal("an empty directory must refuse boot")
		}
		base := t.TempDir()
		if _, err := NewScratch(good(base + "/sub/../sub")); err == nil {
			t.Fatal("a directory containing '..' must refuse boot")
		}
	})
	t.Run("missing base is not created", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "nope")
		if _, err := NewScratch(good(missing)); err == nil {
			t.Fatal("a missing base must refuse boot")
		}
		if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the base must not be created: %v", err)
		}
	})
	t.Run("an unclean base is cleaned", func(t *testing.T) {
		base := t.TempDir()
		if err := os.Mkdir(filepath.Join(base, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		s, err := NewScratch(good(base + "/./sub//"))
		if err != nil {
			t.Fatalf("unclean base: %v", err)
		}
		defer func() { _ = s.Close() }()
		if want := filepath.Join(base, "sub", "uzi-pushbroker"); s.privPath != want {
			t.Fatalf("private root = %q, want %q", s.privPath, want)
		}
	})
	t.Run("symlink at the private root is not followed", func(t *testing.T) {
		base := t.TempDir()
		elsewhere := t.TempDir()
		if err := os.Symlink(elsewhere, filepath.Join(base, "uzi-pushbroker")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewScratch(good(base)); err == nil {
			t.Fatal("a symlink at the private root must refuse boot")
		}
		if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
			t.Fatalf("boot wrote through the symlink: %v", entries)
		}
	})
	t.Run("regular file at the private root", func(t *testing.T) {
		base := t.TempDir()
		if err := os.WriteFile(filepath.Join(base, "uzi-pushbroker"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewScratch(good(base)); err == nil {
			t.Fatal("a file at the private root must refuse boot")
		}
	})
	t.Run("private root readable by others", func(t *testing.T) {
		base := t.TempDir()
		priv := filepath.Join(base, "uzi-pushbroker")
		if err := os.Mkdir(priv, 0o700); err != nil {
			t.Fatal(err)
		}
		mustChmod(t, priv, 0o750)
		if _, err := NewScratch(good(base)); err == nil {
			t.Fatal("a private root with group bits must refuse boot")
		}
	})
}

func TestScratchBootRefusesSwapBetweenLstatAndOpenRoot(t *testing.T) {
	base := t.TempDir()
	priv := filepath.Join(base, "uzi-pushbroker")
	_, err := NewScratch(ScratchConfig{
		Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour,
		seam: &scratchOps{afterPrivLstat: func() {
			// An attacker with the base writable swaps the directory after it was checked.
			if err := os.Rename(priv, priv+".old"); err != nil {
				t.Errorf("swap: %v", err)
				return
			}
			if err := os.Mkdir(priv, 0o700); err != nil {
				t.Errorf("swap: %v", err)
			}
		}},
	})
	if err == nil {
		t.Fatal("a private root swapped between Lstat and OpenRoot must refuse boot")
	}
	if entries, _ := os.ReadDir(priv); len(entries) != 0 {
		t.Fatalf("boot wrote into the swapped-in directory: %v", entries)
	}
}

func TestScratchHandleIsNotRedirectedByALaterSwap(t *testing.T) {
	s := newTestScratch(t)
	base := filepath.Dir(s.privPath)
	elsewhere := t.TempDir()
	moved := filepath.Join(base, "moved-away")
	if err := os.Rename(s.privPath, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, s.privPath); err != nil {
		t.Fatal(err)
	}
	r := mustBegin(t, s)
	f, err := r.fs().Create("objects/x")
	if err != nil {
		t.Fatalf("create through the request fs: %v", err)
	}
	if _, err := f.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("the symlinked directory was written through: %v", entries)
	}
	hasReq := func() bool {
		entries, _ := os.ReadDir(moved)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), scratchReqPrefix) {
				return true
			}
		}
		return false
	}
	if !hasReq() {
		t.Fatal("the request directory must live under the directory the handle opened")
	}
	r.release()
	if hasReq() {
		t.Fatal("release must remove the request directory from the directory the handle opened")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("release touched the symlinked directory: %v", entries)
	}
	if err := os.Remove(s.privPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, s.privPath); err != nil {
		t.Fatal(err)
	}
	requireClean(t, s)
}

func TestScratchRefusesASecondLockHolder(t *testing.T) {
	if !scratchLockSupported {
		t.Skip("no exclusive root lock on this platform")
	}
	first := newTestScratch(t)
	base := filepath.Dir(first.privPath)
	cfg := ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour}
	if _, err := NewScratch(cfg); err == nil {
		t.Fatal("a second process on the same scratch root must refuse boot")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := NewScratch(cfg)
	if err != nil {
		t.Fatalf("the lock must be free once the first holder closed: %v", err)
	}
	_ = second.Close()
}

// leftoverReq builds what a crash leaves: a request directory with files and a nested
// directory under priv.
func leftoverReq(t testing.TB, priv, name string, size int) string {
	t.Helper()
	dir := filepath.Join(priv, name)
	if err := os.MkdirAll(filepath.Join(dir, "objects", "ab"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "ab", "blob"), randBytes(t, size), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestScratchReclaimKeepsBoundaryNames(t *testing.T) {
	base := t.TempDir()
	priv := filepath.Join(base, "uzi-pushbroker")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "sentinel"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := "req-" + hex32
	survivors := map[string]func(){
		"req-" + hex32[:31]:                    func() { leftoverReq(t, priv, "req-"+hex32[:31], 4096) },
		"req-" + hex32 + "0":                   func() { leftoverReq(t, priv, "req-"+hex32+"0", 4096) },
		"req-" + strings.ToUpper(hex32):        func() { leftoverReq(t, priv, "req-"+strings.ToUpper(hex32), 4096) },
		"req-" + hex32 + "x":                   func() { leftoverReq(t, priv, "req-"+hex32+"x", 4096) },
		"req-aaaaaaaabbbbbbbbccccccccdddddddd": func() { mustWrite(t, filepath.Join(priv, "req-aaaaaaaabbbbbbbbccccccccdddddddd"), []byte("a file")) },
		"req-11111111222222223333333344444444": func() { mustSymlink(t, outside, filepath.Join(priv, "req-11111111222222223333333344444444")) },
		".lock":                                func() { mustWrite(t, filepath.Join(priv, ".lock"), nil) },
		"unrelated-file":                       func() { mustWrite(t, filepath.Join(priv, "unrelated-file"), randBytes(t, 8192)) },
		"unrelated-dir":                        func() { leftoverReq(t, priv, "unrelated-dir", 4096) },
	}
	for _, mk := range survivors {
		mk()
	}
	leftoverReq(t, priv, valid, 64<<10)
	mustWrite(t, filepath.Join(priv, ".alloc-probe"), randBytes(t, 1<<20))
	mustWrite(t, filepath.Join(base, "beside-the-root"), []byte("keep"))

	var mu sync.Mutex
	var removed []string
	s, err := NewScratch(ScratchConfig{
		Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour,
		seam: &scratchOps{removeAll: func(r *os.Root, name string) error {
			mu.Lock()
			removed = append(removed, name)
			mu.Unlock()
			return r.RemoveAll(name)
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	mu.Lock()
	gotRemoved := append([]string(nil), removed...)
	mu.Unlock()
	if len(gotRemoved) != 1 || gotRemoved[0] != valid {
		t.Fatalf("reclaim removed %v, want exactly [%s]", gotRemoved, valid)
	}
	if _, err := os.Lstat(filepath.Join(priv, valid)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the well-formed leftover must be gone: %v", err)
	}
	var want int64
	for name := range survivors {
		if _, err := os.Lstat(filepath.Join(priv, name)); err != nil {
			t.Fatalf("boundary name %q must survive reclaim: %v", name, err)
		}
		if name != ".lock" {
			want += physicalBytes(t, filepath.Join(priv, name), true)
		}
	}
	if b, err := readFile(filepath.Join(outside, "sentinel")); err != nil || string(b) != "keep" {
		t.Fatalf("the symlink target was touched: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(base, "beside-the-root")); err != nil {
		t.Fatalf("a file beside the private root must survive: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(priv, ".alloc-probe")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a stale probe must be overwritten and removed at boot: %v", err)
	}
	if got := s.Used(); got != want {
		t.Fatalf("Used() = %d, want the walked bytes of the survivors, %d (lock and probe excluded)", got, want)
	}
	if s.retryLen() != 0 {
		t.Fatalf("nothing failed, so nothing is queued; got %d entries", s.retryLen())
	}

	// End clean: remove the survivors and boot again.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for name := range survivors {
		if name != ".lock" {
			if err := os.RemoveAll(filepath.Join(priv, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	fresh, err := NewScratch(ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	requireClean(t, fresh)
}

// readFile reads a file under a test's own temporary directory.
func readFile(path string) ([]byte, error) {
	return os.ReadFile(path) //nolint:gosec // G304: a path under this test's own temporary directory.
}

// mustChmod changes a test directory's mode; the mode is a parameter so that the
// permission rules (which look at literal modes) see a test fixture, not production code.
func mustChmod(t testing.TB, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func mustWrite(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t testing.TB, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestScratchReclaimRemovesLeftoversAndChargesWhatRemains(t *testing.T) {
	if !scratchLockSupported {
		t.Skip("reclaim does not run without the root lock")
	}
	base := t.TempDir()
	priv := filepath.Join(base, "uzi-pushbroker")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	leftoverReq(t, priv, "req-"+hex32, 256<<10)
	leftoverReq(t, priv, "req-ffffffffffffffffffffffffffffffff", 256<<10)
	mustWrite(t, filepath.Join(priv, "keep.bin"), randBytes(t, 1<<20))
	want := physicalBytes(t, filepath.Join(priv, "keep.bin"), true)

	s, err := NewScratch(ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if left := reqDirs(t, s); len(left) != 0 {
		t.Fatalf("leftovers survive reclaim: %v", left)
	}
	if got := s.Used(); got != want {
		t.Fatalf("Used() = %d, want the walked bytes of keep.bin, %d", got, want)
	}
	if _, err := os.Lstat(filepath.Join(priv, "keep.bin")); err != nil {
		t.Fatalf("an unrelated file must survive: %v", err)
	}
}

func TestScratchReclaimLeftoverIsQueuedAndDrainedByTheLoop(t *testing.T) {
	if !scratchLockSupported {
		t.Skip("reclaim does not run without the root lock")
	}
	base := t.TempDir()
	priv := filepath.Join(base, "uzi-pushbroker")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := leftoverReq(t, priv, "req-"+hex32, 1<<20)
	want := physicalBytes(t, dir, true)

	// A partial reclaim failure must not refuse boot: the leftover joins the retry list.
	s, err := NewScratch(ScratchConfig{
		Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: 10 * time.Millisecond,
		seam: &scratchOps{
			removeAll: func(*os.Root, string) error { return syscall.EIO },
			// Hold the loop's removal off until the test has looked at the queued entry.
			remove: func(r *os.Root, name string) error { return syscall.EIO },
		},
	})
	if err != nil {
		t.Fatalf("a failed reclaim must not refuse boot: %v", err)
	}
	defer func() { _ = s.Close() }()
	if s.retryLen() != 1 {
		t.Fatalf("the unremovable leftover must be queued: %d entries", s.retryLen())
	}
	if got := s.Used(); got != want {
		t.Fatalf("the leftover stays charged at its walked bytes: Used() = %d, want %d", got, want)
	}
	// Let the loop try and fail for a few ticks; the charge must hold.
	time.Sleep(60 * time.Millisecond)
	if s.retryLen() != 1 || s.Used() != want {
		t.Fatalf("a failing removal keeps the entry and its charge: entries=%d used=%d", s.retryLen(), s.Used())
	}

	s.mutateOps(func(o *scratchOps) { o.remove = realOps.remove })
	waitFor(t, "the running loop to drain the leftover", func() bool { return s.retryLen() == 0 })
	if got := s.Used(); got != 0 {
		t.Fatalf("a drained leftover releases exactly its charge: Used() = %d", got)
	}
	requireClean(t, s)
}

func TestScratchDegradedBootRefusesBeginAndTheLoopRecovers(t *testing.T) {
	logs := captureLogs(t)
	base := t.TempDir()
	priv := filepath.Join(base, "uzi-pushbroker")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(priv, "keep.bin"), randBytes(t, 2<<20))
	want := physicalBytes(t, filepath.Join(priv, "keep.bin"), true)

	const total = 64 << 20
	s, err := NewScratch(ScratchConfig{
		Dir: base, TotalBytes: total, RequestBytes: 32 << 20, RetryInterval: 10 * time.Millisecond,
		seam: &scratchOps{walkPrivate: func(*os.Root) (map[string]int64, error) { return nil, syscall.EIO }},
	})
	if err != nil {
		t.Fatalf("a failed charge scan must boot degraded, not refuse: %v", err)
	}
	defer func() { _ = s.Close() }()
	if !s.Degraded() {
		t.Fatal("boot must be degraded after a failed charge scan")
	}
	if got := s.Used(); got != total {
		t.Fatalf("a degraded boot charges the whole total: Used() = %d, want %d", got, total)
	}
	if logs.count("level=ERROR", "booting degraded") != 1 {
		t.Fatalf("an ERROR must be logged on entry, once; logs: %d", logs.count("level=ERROR"))
	}
	for range 3 {
		_, err := s.begin()
		if !errors.Is(err, ErrScratchDegraded) || !errors.Is(err, ErrScratchExhausted) {
			t.Fatalf("a degraded begin = %v, want ErrScratchDegraded matching ErrScratchExhausted", err)
		}
	}
	if errors.Is(ErrScratchExhausted, ErrScratchDegraded) {
		t.Fatal("plain exhaustion must not read as degraded")
	}
	time.Sleep(50 * time.Millisecond)
	if !s.Degraded() {
		t.Fatal("the rescan keeps failing, so the api must stay degraded")
	}

	s.mutateOps(func(o *scratchOps) { o.walkPrivate = realOps.walkPrivate })
	waitFor(t, "the loop's rescan to clear the degraded flag", func() bool { return !s.Degraded() })
	if got := s.Used(); got != want {
		t.Fatalf("the rescan replaces the full-total charge with what it found: Used() = %d, want %d", got, want)
	}
	// The INFO line is written just after the counter and the flag change, outside the mutex.
	waitFor(t, "the recovery INFO line", func() bool { return logs.count("level=INFO", "admission resumes") >= 1 })
	if logs.count("level=INFO", "admission resumes") != 1 {
		t.Fatalf("an INFO must be logged on recovery, once; got %d", logs.count("level=INFO", "admission resumes"))
	}
	r := mustBegin(t, s)
	r.release()
	if got := s.Used(); got != want {
		t.Fatalf("a request after recovery returns the counter exactly: Used() = %d, want %d", got, want)
	}
}

func TestScratchDegradedBootQueuesAnUnremovableLeftoverAtZeroCharge(t *testing.T) {
	if !scratchLockSupported {
		t.Skip("reclaim does not run without the root lock")
	}
	base := t.TempDir()
	priv := filepath.Join(base, "uzi-pushbroker")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := leftoverReq(t, priv, "req-"+hex32, 512<<10)
	s, err := NewScratch(ScratchConfig{
		Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour,
		seam: &scratchOps{
			removeAll:   func(*os.Root, string) error { return syscall.EIO },
			walkPrivate: func(*os.Root) (map[string]int64, error) { return nil, syscall.EIO },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if !s.Degraded() || s.retryLen() != 1 {
		t.Fatalf("want degraded with the leftover queued: degraded=%v entries=%d", s.Degraded(), s.retryLen())
	}
	s.mutateOps(func(o *scratchOps) { o.walkPrivate, o.removeAll = realOps.walkPrivate, realOps.removeAll })
	s.tick()
	if s.Degraded() {
		t.Fatal("one successful tick must recover")
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the tick must also drain the retry list: %v", err)
	}
	requireClean(t, s)
}

func TestScratchAllocationProbe(t *testing.T) {
	t.Run("a stale probe is overwritten and removed and never charged", func(t *testing.T) {
		base := t.TempDir()
		priv := filepath.Join(base, "uzi-pushbroker")
		if err := os.Mkdir(priv, 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(priv, ".alloc-probe"), randBytes(t, 1<<20))
		s, err := NewScratch(ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if _, err := os.Lstat(filepath.Join(priv, ".alloc-probe")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stale probe must be removed: %v", err)
		}
		if s.unit > 1<<20 {
			t.Fatalf("a stale 1 MiB probe must not leak into the measured unit: %d", s.unit)
		}
		requireClean(t, s)
	})
	t.Run("a failed probe falls back to 4096 and warns", func(t *testing.T) {
		logs := captureLogs(t)
		base := t.TempDir()
		priv := filepath.Join(base, "uzi-pushbroker")
		if err := os.Mkdir(priv, 0o700); err != nil {
			t.Fatal(err)
		}
		// A directory at the probe name makes the probe's open fail.
		if err := os.Mkdir(filepath.Join(priv, ".alloc-probe"), 0o700); err != nil {
			t.Fatal(err)
		}
		s, err := NewScratch(ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if s.unit != 4096 {
			t.Fatalf("unit = %d, want the 4096 fallback", s.unit)
		}
		if logs.count("level=WARN", "allocation probe failed") != 1 {
			t.Fatalf("the failed probe must warn once")
		}
		requireClean(t, s)
	})
}

func TestScratchBeginRefusals(t *testing.T) {
	t.Run("process total exhausted", func(t *testing.T) {
		s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 16<<20, 8<<20 })
		r := mustBegin(t, s)
		if err := r.reserve(8<<20 - s.unit); err != nil {
			t.Fatal(err)
		}
		r2 := mustBegin(t, s)
		if err := r2.reserve(8<<20 - s.unit); err != nil {
			t.Fatal(err)
		}
		if _, err := s.begin(); !errors.Is(err, ErrScratchExhausted) || errors.Is(err, ErrScratchDegraded) {
			t.Fatalf("begin on a spent total = %v, want plain ErrScratchExhausted", err)
		}
		r.release()
		r2.release()
		requireClean(t, s)
	})
	t.Run("a request budget below one unit", func(t *testing.T) {
		s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 64<<20, 1024 })
		if _, err := s.begin(); !errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("begin = %v, want ErrScratchRequestBudget", err)
		}
		requireClean(t, s)
	})
	t.Run("a closed scratch", func(t *testing.T) {
		s := newTestScratch(t)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("a second Close must be a no-op: %v", err)
		}
		if _, err := s.begin(); !errors.Is(err, ErrScratchIO) {
			t.Fatalf("begin after Close = %v, want ErrScratchIO", err)
		}
	})
}

func TestScratchDefaultAndConfigure(t *testing.T) {
	if err := CloseDefaultScratch(); err != nil {
		t.Fatal(err)
	}
	if err := CheckDefaultScratchQuiescent(); err != nil {
		t.Fatalf("with no default ever created the check must pass: %v", err)
	}
	logs := captureLogs(t)

	// An unconfigured process gets a per-process temporary root: no loop, one WARN.
	d := scratchFor(nil)
	if scratchFor(nil) != d {
		t.Fatal("the process default must be created once")
	}
	if d.loopDone != nil {
		t.Fatal("the unconfigured default runs no background loop")
	}
	if logs.count("level=WARN", "not configured") != 1 {
		t.Fatalf("one WARN for the unconfigured default, got %d", logs.count("level=WARN", "not configured"))
	}
	if other := newTestScratch(t); scratchFor(other) != other {
		t.Fatal("an explicit Scratch must win over the process default")
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(d.privPath)), "uzi-pushbroker-default-") {
		t.Fatalf("the default must live in an os.MkdirTemp directory, got %s", d.privPath)
	}
	if _, err := ConfigureScratch(ScratchConfig{Dir: t.TempDir(), TotalBytes: 64 << 20, RequestBytes: 32 << 20}); err == nil {
		t.Fatal("configuring after a default exists must fail")
	}

	// The quiescence check sees a live request and a latch.
	r, err := d.begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckDefaultScratchQuiescent(); err == nil {
		t.Fatal("a live request must make the default non-quiescent")
	}
	r.release()
	if err := CheckDefaultScratchQuiescent(); err != nil {
		t.Fatalf("after release the default is quiescent: %v", err)
	}
	r = func() *scratchRequest {
		r, err := d.begin()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}()
	d.setFaultHook(func(op, name string) error {
		if op == "stat" {
			return syscall.EIO
		}
		return nil
	})
	if _, err := r.fs().Stat("x"); !errors.Is(err, syscall.EIO) {
		t.Fatalf("the fault hook must stand in for the OS call: %v", err)
	}
	d.setFaultHook(nil)
	r.release()
	if err := CheckDefaultScratchQuiescent(); err == nil {
		t.Fatal("a request that latched an I/O error must make the check fail")
	}

	dir := d.autoDir
	if err := CloseDefaultScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("closing the unconfigured default removes its temporary directory: %v", err)
	}

	// A configured default.
	cfg := ScratchConfig{Dir: t.TempDir(), TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour}
	c, err := ConfigureScratch(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if scratchFor(nil) != c || c.loopDone == nil {
		t.Fatal("the configured Scratch must be the process default and run its loop")
	}
	if _, err := ConfigureScratch(cfg); err == nil {
		t.Fatal("a second ConfigureScratch must fail")
	}
	if err := CloseDefaultScratch(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.loopDone:
	default:
		t.Fatal("closing the default must stop its loop")
	}
}
