package pushbroker

// SIGKILL crash recovery: a child process writes real data through a Scratch request and
// blocks; the parent kills it with SIGKILL and boots a new Scratch on the same base.

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	crashChildEnv  = "UZI_SCRATCH_CRASH_CHILD_BASE"
	crashMarkerEnv = "UZI_SCRATCH_CRASH_CHILD_MARKER"
	crashBytesEnv  = "UZI_SCRATCH_CRASH_CHILD_BYTES"
)

// TestScratchCrashChild is the child half of the crash tests. It does nothing unless this
// test binary was re-executed with the crash environment, in which case it writes at least
// the requested bytes through a Scratch request, proves the walked st_blocks, writes a marker
// OUTSIDE the private root and blocks until it is killed.
func TestScratchCrashChild(t *testing.T) {
	base := os.Getenv(crashChildEnv)
	if base == "" {
		t.Skip("helper process of the crash tests")
	}
	die := func(code int, format string, args ...any) {
		fmt.Fprintf(os.Stderr, "crash child: "+format+"\n", args...)
		os.Exit(code)
	}
	time.AfterFunc(3*time.Minute, func() { die(3, "gave up waiting to be killed") })
	want, err := strconv.ParseInt(os.Getenv(crashBytesEnv), 10, 64)
	if err != nil {
		die(4, "bad byte count: %v", err)
	}
	s, err := NewScratch(ScratchConfig{Dir: base, TotalBytes: 2 << 30, RequestBytes: 1 << 30, RetryInterval: time.Hour})
	if err != nil {
		die(5, "NewScratch: %v", err)
	}
	r, err := s.begin()
	if err != nil {
		die(6, "begin: %v", err)
	}
	f, err := r.fs().Create("objects/pack/crash.pack")
	if err != nil {
		die(7, "create: %v", err)
	}
	chunk := make([]byte, 1<<20)
	for written := int64(0); written < want; written += int64(len(chunk)) {
		if _, err := rand.Read(chunk); err != nil {
			die(8, "rand: %v", err)
		}
		if _, err := f.Write(chunk); err != nil {
			die(9, "write: %v", err)
		}
	}
	if err := r.reconcile(); err != nil {
		die(10, "reconcile: %v", err)
	}
	walked, err := r.walked(false)
	if err != nil || walked < want {
		die(11, "walked %d bytes (%v), want at least %d", walked, err, want)
	}
	if err := os.WriteFile(os.Getenv(crashMarkerEnv), []byte("ready"), 0o600); err != nil { //nolint:gosec // G703: the marker path is set by the parent test (crashLeaveBehind) under its own base, never by input.
		die(12, "marker: %v", err)
	}
	select {}
}

// crashLeaveBehind is the helper the crash tests, and any test that needs a crashed
// process's residue, call: it re-executes this test binary as a child that writes at least
// minBytes of real data through a Scratch request on base, waits for the child's marker,
// kills it with SIGKILL, verifies the allocation is on disk and returns the name of the
// req-* directory the dead child left under <base>/uzi-pushbroker. base must exist; the
// caller owns any chmod g+s on it.
func crashLeaveBehind(t testing.TB, base string, minBytes int64) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var tag [6]byte
	if _, err := rand.Read(tag[:]); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, fmt.Sprintf("crash-child-ready-%x", tag))
	cmd := exec.Command(exe, "-test.run=^TestScratchCrashChild$", "-test.count=1") //nolint:gosec // G204: re-executes this test binary with a fixed argument list.
	cmd.Env = append(os.Environ(),
		crashChildEnv+"="+base, crashMarkerEnv+"="+marker, crashBytesEnv+"="+strconv.FormatInt(minBytes, 10))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the crash child: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	deadline := time.Now().Add(90 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-waited:
			t.Fatalf("the crash child exited before it was ready: %v\n%s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			werr := <-waited
			t.Fatalf("the crash child never became ready (killed: %v)\n%s", werr, out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL: no deferred cleanup, no Close, no release
		t.Fatalf("kill the crash child: %v", err)
	}
	werr := <-waited
	var ee *exec.ExitError
	if !errors.As(werr, &ee) {
		t.Fatalf("the crash child was not killed: %v", werr)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("the crash child did not die of SIGKILL: %v\n%s", werr, out.String())
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	priv := filepath.Join(base, "uzi-pushbroker")
	entries, err := os.ReadDir(priv)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), scratchReqPrefix) {
			left = append(left, e.Name())
		}
	}
	if len(left) != 1 {
		t.Fatalf("the dead child must leave exactly one request directory, found %v", left)
	}
	if got := physicalBytes(t, filepath.Join(priv, left[0]), true); got < minBytes {
		t.Fatalf("the dead child's request directory allocates %d bytes on disk, want at least %d", got, minBytes)
	}
	return left[0]
}

func TestScratchSurvivesASIGKILLOfTheProcess(t *testing.T) {
	if !scratchLockSupported {
		t.Skip("reclaim needs the root lock")
	}
	const crashBytes = 8 << 20
	base := t.TempDir()
	trySetgid(t, base) // the plan's setgid base when the platform keeps the bit; the scenario runs either way
	priv := filepath.Join(base, "uzi-pushbroker")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	insideData := randBytes(t, 1<<20)
	mustWrite(t, filepath.Join(priv, "unrelated-inside.bin"), insideData)
	mustWrite(t, filepath.Join(base, "unrelated-beside.txt"), []byte("beside"))
	cfg := ScratchConfig{Dir: base, TotalBytes: 64 << 20, RequestBytes: 32 << 20, RetryInterval: time.Hour}

	s0, err := NewScratch(cfg)
	if err != nil {
		t.Fatal(err)
	}
	baseline := s0.Used()
	if want := physicalBytes(t, filepath.Join(priv, "unrelated-inside.bin"), true); baseline != want {
		t.Fatalf("baseline = %d, want the unrelated file's %d", baseline, want)
	}
	if err := s0.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("reclaim removes the residue and the budget returns to the baseline", func(t *testing.T) {
		req := crashLeaveBehind(t, base, crashBytes)

		// A total the residue alone would overflow: only reclaim lets it boot with room.
		small := cfg
		small.TotalBytes, small.RequestBytes = 9<<20, 4<<20
		s, err := NewScratch(small)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if _, err := os.Lstat(filepath.Join(priv, req)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("reclaim must remove the dead child's directory: %v", err)
		}
		if got := s.Used(); got != baseline {
			t.Fatalf("Used() = %d, want the pre-crash baseline %d", got, baseline)
		}
		if s.retryLen() != 0 {
			t.Fatalf("a clean reclaim queues nothing: %d", s.retryLen())
		}
		// A request fits again, which it could not have with 8 MiB of residue charged to a 9 MiB total.
		r := mustBegin(t, s)
		if err := r.reserve(4<<20 - s.unit); err != nil {
			t.Fatalf("a request must fit after reclaim: %v", err)
		}
		r.release()
		if got := s.Used(); got != baseline {
			t.Fatalf("Used() = %d after the request, want %d", got, baseline)
		}
		if b, err := readFile(filepath.Join(priv, "unrelated-inside.bin")); err != nil || !bytes.Equal(b, insideData) {
			t.Fatalf("an unrelated file inside the private root must survive: %v", err)
		}
		if b, err := readFile(filepath.Join(base, "unrelated-beside.txt")); err != nil || string(b) != "beside" {
			t.Fatalf("an unrelated file beside the private root must survive: %q %v", b, err)
		}
	})

	t.Run("an entry that cannot be removed stays charged and listed", func(t *testing.T) {
		req := crashLeaveBehind(t, base, crashBytes)
		leftover := physicalBytes(t, filepath.Join(priv, req), true)

		failing := cfg
		failing.seam = &scratchOps{
			removeAll: func(*os.Root, string) error { return syscall.EIO },
			remove:    func(*os.Root, string) error { return syscall.EIO },
		}
		s, err := NewScratch(failing)
		if err != nil {
			t.Fatalf("an unremovable leftover must not refuse boot: %v", err)
		}
		defer func() { _ = s.Close() }()
		if got, want := s.Used(), baseline+leftover; got != want {
			t.Fatalf("Used() = %d, want the baseline plus the leftover's walked bytes, %d", got, want)
		}
		if s.retryLen() != 1 {
			t.Fatalf("the leftover must be listed: %d", s.retryLen())
		}
		s.retryOnce()
		if got, want := s.Used(), baseline+leftover; got != want || s.retryLen() != 1 {
			t.Fatalf("a failed retry keeps the charge and the entry: used=%d (want %d) entries=%d", got, want, s.retryLen())
		}
		s.mutateOps(func(o *scratchOps) { o.remove = realOps.remove })
		s.retryOnce()
		if got := s.Used(); got != baseline || s.retryLen() != 0 {
			t.Fatalf("a verified removal returns the budget to the baseline: used=%d entries=%d", got, s.retryLen())
		}
		if _, err := os.Lstat(filepath.Join(priv, req)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the directory must be gone: %v", err)
		}
	})

	// End clean: no unrelated residue, nothing charged.
	if err := os.Remove(filepath.Join(priv, "unrelated-inside.bin")); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewScratch(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	requireClean(t, fresh)
}
