package pushbroker

// A billy filesystem over one request's *os.Root, so go-git can use the disk scratch with
// every access confined to the request directory.
//
// Fidelity rules go-git leans on:
//
//   - Errors come back exactly as os.Root returned them (*fs.PathError, unwrapped), because
//     go-git detects absence with os.IsNotExist, which does not see through %w.
//   - Every file reports a root-relative Name(): os.Root file names are absolute, and go-git
//     reopens files by Name() (packfile reads, the large-object reader, the object writer's
//     save and rename).
//   - Like billy's osfs, OpenFile (create), Rename, TempFile, Symlink and MkdirAll create
//     missing parents; each directory this adapter creates reserves one allocation unit.
//
// Two things osfs does that this adapter does not: TempFile("") is refused (there is no OS
// temporary directory to fall back to), and Chmod is not implemented, so go-git leaves
// pack and loose-object files at their creation mode inside the 0700 request directory.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/go-git/go-billy/v5"
)

var errTempFileNoDir = errors.New("scratch TempFile requires a directory")

var (
	_ billy.Filesystem = (*rootFS)(nil)
	_ billy.File       = (*scratchFile)(nil)
)

// rootFS is the billy.Filesystem over one os.Root of a request: the request's own root, or
// a Chroot handle below it.
type rootFS struct {
	req  *scratchRequest
	root *os.Root
	// prefix is this handle's request-root-relative slash path ("" for the request root).
	prefix string
}

// full is the request-root-relative name the fault hook sees.
func (f *rootFS) full(name string) string {
	n := path.Clean(filepath.ToSlash(name))
	if f.prefix == "" {
		return n
	}
	if n == "." {
		return f.prefix
	}
	return path.Join(f.prefix, n)
}

// fault consults the per-Scratch fault hook before an OS call.
func (f *rootFS) fault(op, name string) error {
	return f.req.s.fault(op, f.full(name))
}

func (f *rootFS) Create(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (f *rootFS) Open(name string) (billy.File, error) {
	if err := f.fault("open", name); err != nil {
		return nil, f.req.observe("open", err)
	}
	return f.open(name, os.O_RDONLY, 0)
}

func (f *rootFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	if err := f.fault("openfile", name); err != nil {
		return nil, f.req.observe("openfile", err)
	}
	return f.open(name, flag, perm)
}

// open is the shared open path: for a creating open it makes the parents and reserves the
// new file's allocation unit before the file exists.
func (f *rootFS) open(name string, flag int, perm os.FileMode) (billy.File, error) {
	r := f.req
	if flag&os.O_CREATE != 0 {
		if err := f.ensureParents(name); err != nil {
			return nil, err
		}
		if err := f.reserveIfNew(name); err != nil {
			return nil, err
		}
	}
	file, err := f.root.OpenFile(name, flag, perm.Perm()&^0o077)
	if err != nil {
		return nil, r.observe("openfile", err)
	}
	return f.track(file, name)
}

// track wraps an opened file and registers it for release.
func (f *rootFS) track(file *os.File, name string) (billy.File, error) {
	sf := &scratchFile{fsys: f, f: file, name: name}
	if !f.req.trackFile(sf) {
		_ = file.Close()
		return nil, &fs.PathError{Op: "openat", Path: name, Err: os.ErrClosed}
	}
	return sf, nil
}

// reserveIfNew reserves one allocation unit when name does not exist yet.
func (f *rootFS) reserveIfNew(name string) error {
	_, err := f.root.Lstat(name)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return f.req.reserveCreate()
	default:
		return f.req.observe("lstat", err)
	}
}

// ensureParents creates the missing parent directories of name.
func (f *rootFS) ensureParents(name string) error {
	dir := path.Dir(path.Clean(filepath.ToSlash(name)))
	if dir == "." || dir == "/" {
		return nil
	}
	return f.mkdirAll(dir)
}

// mkdirAll creates dir and its missing parents with mode 0700, reserving one allocation
// unit per directory it creates.
func (f *rootFS) mkdirAll(dir string) error {
	r := f.req
	dir = path.Clean(filepath.ToSlash(dir))
	if dir == "." {
		return nil
	}
	fi, err := f.root.Stat(dir)
	switch {
	case err == nil:
		if fi.IsDir() {
			return nil
		}
		return r.observe("mkdir", &fs.PathError{Op: "mkdirat", Path: dir, Err: syscall.ENOTDIR})
	case !errors.Is(err, fs.ErrNotExist):
		return r.observe("stat", err)
	}
	cur := ""
	for _, part := range strings.Split(dir, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = path.Join(cur, part)
		fi, err := f.root.Stat(cur)
		if err == nil {
			if fi.IsDir() {
				continue
			}
			return r.observe("mkdir", &fs.PathError{Op: "mkdirat", Path: cur, Err: syscall.ENOTDIR})
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return r.observe("stat", err)
		}
		if err := r.reserveCreate(); err != nil {
			return err
		}
		if err := f.root.Mkdir(cur, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return r.observe("mkdir", err)
		}
	}
	return nil
}

func (f *rootFS) MkdirAll(name string, _ os.FileMode) error {
	if err := f.fault("mkdir", name); err != nil {
		return f.req.observe("mkdir", err)
	}
	return f.mkdirAll(name)
}

func (f *rootFS) Stat(name string) (os.FileInfo, error) {
	if err := f.fault("stat", name); err != nil {
		return nil, f.req.observe("stat", err)
	}
	fi, err := f.root.Stat(name)
	return fi, f.req.observe("stat", err)
}

func (f *rootFS) Lstat(name string) (os.FileInfo, error) {
	if err := f.fault("lstat", name); err != nil {
		return nil, f.req.observe("lstat", err)
	}
	fi, err := f.root.Lstat(name)
	return fi, f.req.observe("lstat", err)
}

func (f *rootFS) Rename(oldpath, newpath string) error {
	if err := f.fault("rename", oldpath); err != nil {
		return f.req.observe("rename", err)
	}
	if err := f.ensureParents(newpath); err != nil {
		return err
	}
	return f.req.observe("rename", f.root.Rename(oldpath, newpath))
}

func (f *rootFS) Remove(name string) error {
	if err := f.fault("remove", name); err != nil {
		return f.req.observe("remove", err)
	}
	return f.req.observe("remove", f.root.Remove(name))
}

func (f *rootFS) Join(elem ...string) string { return filepath.Join(elem...) }

// ReadDir is Open plus ReadDir, sorted by name; each entry's FileInfo is read relative to
// the handle.
func (f *rootFS) ReadDir(name string) ([]os.FileInfo, error) {
	r := f.req
	if err := f.fault("readdir", name); err != nil {
		return nil, r.observe("readdir", err)
	}
	d, err := f.root.Open(name)
	if err != nil {
		return nil, r.observe("readdir", err)
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return nil, r.observe("readdir", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	infos := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		fi, err := f.root.Lstat(path.Join(filepath.ToSlash(name), e.Name()))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, r.observe("lstat", err)
		}
		infos = append(infos, fi)
	}
	return infos, nil
}

// TempFile creates a uniquely named file in dir (random suffix, O_EXCL) and reserves its
// allocation unit. An empty dir is refused: this adapter has no OS temporary directory.
func (f *rootFS) TempFile(dir, prefix string) (billy.File, error) {
	r := f.req
	if dir == "" {
		return nil, r.observe("tempfile", &fs.PathError{Op: "tempfile", Path: "", Err: errTempFileNoDir})
	}
	if strings.ContainsAny(prefix, `/\`) {
		return nil, r.observe("tempfile", &fs.PathError{Op: "tempfile", Path: prefix, Err: errors.New("prefix contains a path separator")})
	}
	if err := f.mkdirAll(dir); err != nil {
		return nil, err
	}
	if err := r.reserveCreate(); err != nil {
		return nil, err
	}
	for range 100 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, r.observe("tempfile", err)
		}
		name := filepath.Join(dir, prefix+hex.EncodeToString(rnd[:]))
		if err := f.fault("openfile", name); err != nil {
			return nil, r.observe("openfile", err)
		}
		file, err := f.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, r.observe("openfile", err)
		}
		return f.track(file, name)
	}
	return nil, r.observe("tempfile", &fs.PathError{Op: "tempfile", Path: dir, Err: fs.ErrExist})
}

func (f *rootFS) Symlink(target, link string) error {
	r := f.req
	if err := f.fault("symlink", link); err != nil {
		return r.observe("symlink", err)
	}
	if err := f.ensureParents(link); err != nil {
		return err
	}
	if err := r.reserveCreate(); err != nil {
		return err
	}
	return r.observe("symlink", f.root.Symlink(target, link))
}

func (f *rootFS) Readlink(link string) (string, error) {
	if err := f.fault("readlink", link); err != nil {
		return "", f.req.observe("readlink", err)
	}
	target, err := f.root.Readlink(link)
	return target, f.req.observe("readlink", err)
}

// Chroot opens name as a new root below this handle. The handle is tracked and closed at
// release.
func (f *rootFS) Chroot(name string) (billy.Filesystem, error) {
	r := f.req
	if err := f.fault("chroot", name); err != nil {
		return nil, r.observe("chroot", err)
	}
	rt, err := f.root.OpenRoot(name)
	if err != nil {
		return nil, r.observe("chroot", err)
	}
	if !r.trackRoot(rt) {
		_ = rt.Close()
		return nil, &fs.PathError{Op: "openat", Path: name, Err: os.ErrClosed}
	}
	return &rootFS{req: r, root: rt, prefix: f.full(name)}, nil
}

// Root returns the handle's location relative to the request directory.
func (f *rootFS) Root() string {
	return path.Join("/", f.prefix)
}

// scratchFile is a billy.File over an *os.File opened through a request root. It embeds no
// *os.File, so no promoted method (ReadFrom, WriteAt, WriteString) can write around the
// reservation.
type scratchFile struct {
	fsys   *rootFS
	f      *os.File
	name   string
	closed atomic.Bool
}

func (sf *scratchFile) req() *scratchRequest { return sf.fsys.req }

func (sf *scratchFile) fault(op string) error {
	return sf.req().s.fault(op, sf.fsys.full(sf.name))
}

// Name is the root-relative name the file was opened by, so a caller can reopen it through
// the same filesystem.
func (sf *scratchFile) Name() string { return sf.name }

// Write reserves each chunk of at most 1 MiB against both budgets before issuing it. A chunk
// that would exceed either budget is refused and not written; the bytes of earlier chunks
// stay written and are reported.
func (sf *scratchFile) Write(p []byte) (int, error) {
	r := sf.req()
	if err := sf.fault("write"); err != nil {
		return 0, r.observe("write", err)
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), scratchChunk)
		if err := r.reserve(int64(n)); err != nil {
			return written, err
		}
		w, err := sf.f.Write(p[:n])
		written += w
		if err != nil {
			return written, r.observe("write", err)
		}
		p = p[n:]
	}
	return written, nil
}

func (sf *scratchFile) Read(p []byte) (int, error) {
	r := sf.req()
	if err := sf.fault("read"); err != nil {
		return 0, r.observe("read", err)
	}
	n, err := sf.f.Read(p)
	return n, r.observe("read", err)
}

func (sf *scratchFile) ReadAt(p []byte, off int64) (int, error) {
	r := sf.req()
	if err := sf.fault("readat"); err != nil {
		return 0, r.observe("readat", err)
	}
	n, err := sf.f.ReadAt(p, off)
	return n, r.observe("readat", err)
}

func (sf *scratchFile) Seek(offset int64, whence int) (int64, error) {
	r := sf.req()
	if err := sf.fault("seek"); err != nil {
		return 0, r.observe("seek", err)
	}
	pos, err := sf.f.Seek(offset, whence)
	return pos, r.observe("seek", err)
}

func (sf *scratchFile) Truncate(size int64) error {
	r := sf.req()
	if err := sf.fault("truncate"); err != nil {
		return r.observe("truncate", err)
	}
	return r.observe("truncate", sf.f.Truncate(size))
}

// Close closes the file once; later calls return nil, so go-git's several owners of one
// descriptor never see (or latch) a spurious already-closed error.
func (sf *scratchFile) Close() error {
	if !sf.closed.CompareAndSwap(false, true) {
		return nil
	}
	r := sf.req()
	r.untrackFile(sf)
	herr := sf.fault("close")
	err := sf.f.Close()
	if herr != nil {
		err = herr
	}
	return r.observe("close", err)
}

// closeQuiet is release's close: idempotent, errors dropped, nothing observed.
func (sf *scratchFile) closeQuiet() {
	if sf.closed.CompareAndSwap(false, true) {
		_ = sf.f.Close()
	}
}

// Lock and Unlock are no-ops: the request directory is private to one broker request.
func (sf *scratchFile) Lock() error   { return nil }
func (sf *scratchFile) Unlock() error { return nil }
