package pushbroker

// The I/O-error latch: which OS-call errors it records and which it lets through.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"testing"

	"github.com/go-git/go-billy/v5"
)

// runOp performs one rootFS call of the named hook op and returns its error. seed is an
// existing file with content, open as f.
func runOp(t *testing.T, r *scratchRequest, op string, f billy.File) error {
	t.Helper()
	fsys := r.fs()
	buf := make([]byte, 16)
	switch op {
	case "stat":
		_, err := fsys.Stat("seed")
		return err
	case "lstat":
		_, err := fsys.Lstat("seed")
		return err
	case "open":
		g, err := fsys.Open("seed")
		if err == nil {
			_ = g.Close()
		}
		return err
	case "openfile":
		g, err := fsys.OpenFile("fresh", os.O_RDWR|os.O_CREATE, 0o600)
		if err == nil {
			_ = g.Close()
		}
		return err
	case "read":
		_, err := f.Read(buf)
		return err
	case "readat":
		_, err := f.ReadAt(buf, 0)
		return err
	case "write":
		_, err := f.Write([]byte("x"))
		return err
	case "readdir":
		_, err := fsys.ReadDir(".")
		return err
	case "remove":
		return fsys.Remove("seed")
	case "rename":
		return fsys.Rename("seed", "renamed")
	case "mkdir":
		return fsys.MkdirAll("newdir", 0o755)
	}
	t.Fatalf("unknown op %q", op)
	return nil
}

func TestScratchLatchClassification(t *testing.T) {
	escape := &fs.PathError{Op: "openat", Path: "../x", Err: errors.New("path escapes from parent")}
	cases := []struct {
		name string
		err  error
		op   string
		// latched: the first OS error is recorded. exhausted and budget: the refusal class.
		latched, exhausted, budget bool
	}{
		// Everything else is latched.
		{name: "EIO on stat", err: syscall.EIO, op: "stat", latched: true},
		{name: "EIO on lstat", err: syscall.EIO, op: "lstat", latched: true},
		{name: "EIO on open", err: syscall.EIO, op: "open", latched: true},
		{name: "EIO on openfile", err: syscall.EIO, op: "openfile", latched: true},
		{name: "EIO on read", err: syscall.EIO, op: "read", latched: true},
		{name: "EIO on readat", err: syscall.EIO, op: "readat", latched: true},
		{name: "EIO on write", err: syscall.EIO, op: "write", latched: true},
		{name: "EIO on readdir", err: syscall.EIO, op: "readdir", latched: true},
		{name: "EIO on remove", err: syscall.EIO, op: "remove", latched: true},
		{name: "EIO on rename", err: syscall.EIO, op: "rename", latched: true},
		{name: "EIO on mkdir", err: syscall.EIO, op: "mkdir", latched: true},
		{name: "EMFILE", err: syscall.EMFILE, op: "open", latched: true},
		{name: "EACCES", err: syscall.EACCES, op: "stat", latched: true},
		{name: "EROFS", err: syscall.EROFS, op: "openfile", latched: true},
		{name: "ENOTDIR", err: syscall.ENOTDIR, op: "stat", latched: true},
		{name: "ENAMETOOLONG", err: syscall.ENAMETOOLONG, op: "open", latched: true},
		{name: "path escape", err: escape, op: "open", latched: true},
		{name: "a PathError over EIO", err: &fs.PathError{Op: "statat", Path: "seed", Err: syscall.EIO}, op: "stat", latched: true},
		// Excluded: the normal answers of a probing caller.
		{name: "ENOENT", err: syscall.ENOENT, op: "stat"},
		{name: "a PathError over ENOENT", err: &fs.PathError{Op: "openat", Path: "seed", Err: syscall.ENOENT}, op: "open"},
		{name: "fs.ErrNotExist", err: fs.ErrNotExist, op: "lstat"},
		{name: "EEXIST", err: syscall.EEXIST, op: "mkdir"},
		{name: "ENOTEMPTY", err: syscall.ENOTEMPTY, op: "remove"},
		{name: "fs.ErrExist", err: fs.ErrExist, op: "rename"},
		{name: "io.EOF from Read", err: io.EOF, op: "read"},
		{name: "io.EOF from ReadAt", err: io.EOF, op: "readat"},
		// The adapter's own refusals and the disk-full class go to the sentinels instead.
		{name: "request budget refusal", err: ErrScratchRequestBudget, op: "write", budget: true},
		{name: "process total refusal", err: ErrScratchExhausted, op: "write", exhausted: true},
		{name: "ENOSPC", err: syscall.ENOSPC, op: "write", exhausted: true},
		{name: "EDQUOT", err: syscall.EDQUOT, op: "openfile", exhausted: true},
		{name: "a PathError over ENOSPC", err: &fs.PathError{Op: "write", Path: "seed", Err: syscall.ENOSPC}, op: "write", exhausted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScratch(t)
			r := mustBegin(t, s)
			f, err := r.fs().Create("seed")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write([]byte("0123456789abcdef0123456789abcdef")); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			s.setFaultHook(func(op, _ string) error {
				if op == tc.op {
					return tc.err
				}
				return nil
			})
			got := runOp(t, r, tc.op, f)
			s.setFaultHook(nil)

			if got == nil {
				t.Fatalf("the injected %v must reach the caller", tc.err)
			}
			if tc.exhausted || tc.budget {
				if !errors.Is(got, tc.err) && !errors.Is(got, ErrScratchExhausted) {
					t.Fatalf("returned %v, want an exhaustion", got)
				}
			} else if !errors.Is(got, tc.err) {
				t.Fatalf("returned %v, want the injected error back unchanged", got)
			}
			if tc.exhausted && !errors.Is(got, ErrScratchExhausted) {
				t.Fatalf("returned %v, want ErrScratchExhausted (ENOSPC maps to the exhaustion sentinel)", got)
			}
			if tc.exhausted && errors.Is(tc.err, syscall.ENOSPC) && !errors.Is(got, syscall.ENOSPC) {
				t.Fatalf("returned %v, the OS error must stay reachable beside the sentinel", got)
			}
			if latched := r.latchErr() != nil; latched != tc.latched {
				t.Fatalf("latched = %v (%v), want %v", latched, r.latchErr(), tc.latched)
			}
			if tc.latched && !errors.Is(r.latchErr(), tc.err) {
				t.Fatalf("latchErr() = %v, want the first OS error %v", r.latchErr(), tc.err)
			}
			wantLatchedReqs := int64(0)
			if tc.latched {
				wantLatchedReqs = 1
			}
			if got := s.latchedReqs.Load(); got != wantLatchedReqs {
				t.Fatalf("latched requests = %d, want %d", got, wantLatchedReqs)
			}
			switch {
			case tc.exhausted && !errors.Is(r.refusalErr(), ErrScratchExhausted):
				t.Fatalf("refusalErr() = %v, want exhaustion", r.refusalErr())
			case tc.budget && !errors.Is(r.refusalErr(), ErrScratchRequestBudget):
				t.Fatalf("refusalErr() = %v, want the request budget", r.refusalErr())
			case !tc.exhausted && !tc.budget && r.refusalErr() != nil:
				t.Fatalf("refusalErr() = %v, want none", r.refusalErr())
			}
			r.release()
			requireClean(t, s)
		})
	}
}

func TestScratchLatchRealOSErrors(t *testing.T) {
	cases := []struct {
		name    string
		run     func(t *testing.T, r *scratchRequest) error
		latched bool
	}{
		{"a missing file is ENOENT", func(t *testing.T, r *scratchRequest) error {
			_, err := r.fs().Stat("nope")
			return err
		}, false},
		{"a missing file opened", func(t *testing.T, r *scratchRequest) error {
			_, err := r.fs().Open("nope")
			return err
		}, false},
		{"a path through a file is ENOTDIR", func(t *testing.T, r *scratchRequest) error {
			f, err := r.fs().Create("file")
			if err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			_, err = r.fs().Stat("file/child")
			return err
		}, true},
		{"removing a non-empty directory is ENOTEMPTY", func(t *testing.T, r *scratchRequest) error {
			f, err := r.fs().Create("d/x")
			if err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			return r.fs().Remove("d")
		}, false},
		{"O_EXCL on an existing file is EEXIST", func(t *testing.T, r *scratchRequest) error {
			f, err := r.fs().Create("file")
			if err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			_, err = r.fs().OpenFile("file", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
			return err
		}, false},
		{"a dot-dot path escape", func(t *testing.T, r *scratchRequest) error {
			_, err := r.fs().Open("../escape")
			return err
		}, true},
		{"an absolute path", func(t *testing.T, r *scratchRequest) error {
			_, err := r.fs().Open("/etc/hostname")
			return err
		}, true},
		{"a symlink out of the request directory", func(t *testing.T, r *scratchRequest) error {
			if err := r.fs().Symlink("/etc", "lnk"); err != nil {
				t.Fatal(err)
			}
			_, err := r.fs().Open("lnk/hostname")
			return err
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScratch(t)
			r := mustBegin(t, s)
			err := tc.run(t, r)
			if err == nil {
				t.Fatal("the call must fail")
			}
			if latched := r.latchErr() != nil; latched != tc.latched {
				t.Fatalf("latched = %v (%v) for %v, want %v", latched, r.latchErr(), err, tc.latched)
			}
			r.release()
			requireClean(t, s)
		})
	}
}

func TestScratchLatchKeepsTheFirstErrorLogsOnceAndStopsAtRelease(t *testing.T) {
	logs := captureLogs(t)
	s := newTestScratch(t)
	r := mustBegin(t, s)
	f, err := r.fs().Create("seed")
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	s.setFaultHook(func(op, _ string) error {
		calls++
		switch op {
		case "stat":
			return syscall.EIO
		case "lstat":
			return syscall.EACCES
		}
		return nil
	})
	_, _ = r.fs().Stat("a")
	_, _ = r.fs().Lstat("b")
	_, _ = r.fs().Stat("c")
	s.setFaultHook(nil)
	if !errors.Is(r.latchErr(), syscall.EIO) || errors.Is(r.latchErr(), syscall.EACCES) {
		t.Fatalf("the latch keeps the FIRST error: %v", r.latchErr())
	}
	if got := s.latchedReqs.Load(); got != 1 {
		t.Fatalf("one request latched, counted %d", got)
	}
	if n := logs.count("level=WARN", "I/O error", "input/output error"); n != 1 {
		t.Fatalf("the errno is logged once per request, got %d lines", n)
	}
	if logs.count("seed") != 0 {
		t.Fatal("logs carry no names from the scratch")
	}

	// Observation stops when release begins: closing and using a released handle latches nothing.
	r2 := mustBegin(t, s)
	f2, err := r2.fs().Create("seed")
	if err != nil {
		t.Fatal(err)
	}
	r2.release()
	if _, err := f2.Read(make([]byte, 4)); err == nil {
		t.Fatal("a read after release must fail")
	}
	if _, err := r2.fs().Stat("seed"); err == nil {
		t.Fatal("a stat after release must fail")
	}
	if r2.latchErr() != nil || s.latchedReqs.Load() != 1 {
		t.Fatalf("errors after release must not latch: %v, %d", r2.latchErr(), s.latchedReqs.Load())
	}
	_ = f
	r.release()
	requireClean(t, s)
}
