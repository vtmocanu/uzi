package pushbroker

// The billy adapter's fidelity to what go-git expects of a filesystem.

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"
)

func TestRootFSNamesAreRootRelativeAndReopenable(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	fsys := r.fs()

	f, err := fsys.Create("objects/pack/one")
	if err != nil {
		t.Fatal(err)
	}
	if f.Name() != "objects/pack/one" {
		t.Fatalf("Name() = %q, want the root-relative name it was opened by (os.Root names are absolute)", f.Name())
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	g, err := fsys.Open(f.Name())
	if err != nil {
		t.Fatalf("go-git reopens files by Name(): %v", err)
	}
	if b, err := io.ReadAll(g); err != nil || string(b) != "hello" {
		t.Fatalf("reopened file = %q, %v", b, err)
	}

	tmp, err := fsys.TempFile(fsys.Join("objects", "pack"), "tmp_pack_")
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(tmp.Name(), "/") || !strings.HasPrefix(tmp.Name(), "objects/pack/tmp_pack_") {
		t.Fatalf("TempFile name = %q, want objects/pack/tmp_pack_<random>", tmp.Name())
	}
	if err := fsys.Rename(tmp.Name(), "objects/pack/pack-x.pack"); err != nil {
		t.Fatalf("go-git renames a temp file by its Name(): %v", err)
	}
	if _, err := fsys.Stat("objects/pack/pack-x.pack"); err != nil {
		t.Fatal(err)
	}
	tmp2, err := fsys.TempFile("objects/pack", "tmp_pack_")
	if err != nil {
		t.Fatal(err)
	}
	if tmp.Name() == tmp2.Name() {
		t.Fatal("two TempFile calls must not choose the same name")
	}
	if err := fsys.Remove(tmp2.Name()); err != nil {
		t.Fatalf("go-git removes a temp file by its Name(): %v", err)
	}

	// A Chroot handle reports names relative to itself.
	ch, err := fsys.Chroot("objects")
	if err != nil {
		t.Fatal(err)
	}
	cf, err := ch.Open("pack/one")
	if err != nil {
		t.Fatal(err)
	}
	if cf.Name() != "pack/one" {
		t.Fatalf("Chroot file Name() = %q, want it relative to the chroot", cf.Name())
	}
	if ch.Root() == fsys.Root() {
		t.Fatalf("Root() must tell the chroot apart: %q vs %q", ch.Root(), fsys.Root())
	}
	r.release()
	requireClean(t, s)
}

// isUnwrappedOSError reports whether err is exactly one of the OS error types, not wrapped
// in anything: a type switch, deliberately, since errors.As would see through a wrapper.
func isUnwrappedOSError(err error) bool {
	switch err.(type) {
	case *fs.PathError, *os.LinkError, *os.SyscallError:
		return true
	}
	return false
}

func TestRootFSAbsenceIsReportedUnwrapped(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	fsys := r.fs()
	checks := map[string]func() error{
		"Stat":     func() error { _, err := fsys.Stat("refs/heads/nope"); return err },
		"Lstat":    func() error { _, err := fsys.Lstat("refs/heads/nope"); return err },
		"Open":     func() error { _, err := fsys.Open("refs/heads/nope"); return err },
		"Remove":   func() error { return fsys.Remove("refs/heads/nope") },
		"Rename":   func() error { return fsys.Rename("nope", "also/nope") },
		"ReadDir":  func() error { _, err := fsys.ReadDir("nodir"); return err },
		"Readlink": func() error { _, err := fsys.Readlink("nope"); return err },
		"Chroot":   func() error { _, err := fsys.Chroot("nodir"); return err },
	}
	for name, run := range checks {
		err := run()
		if err == nil {
			t.Fatalf("%s of a missing path must fail", name)
		}
		if !os.IsNotExist(err) {
			t.Fatalf("%s: os.IsNotExist(%v) = false; go-git detects absence with os.IsNotExist, which does not see through %%w", name, err)
		}
		if !isUnwrappedOSError(err) {
			t.Fatalf("%s: error type %T, want os.Root's own unwrapped error (a *fs.PathError, *os.LinkError or *os.SyscallError)", name, err)
		}
	}
	if r.latchErr() != nil {
		t.Fatalf("absence is never latched: %v", r.latchErr())
	}
	r.release()
	requireClean(t, s)
}

func TestRootFSTempFileRefusesAnEmptyDirectory(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	if f, err := r.fs().TempFile("", "tmp_"); err == nil {
		_ = f.Close()
		t.Fatal(`TempFile("") must be refused: there is no OS temporary directory to fall back to`)
	}
	if _, err := r.fs().TempFile("objects", "a/b"); err == nil {
		t.Fatal("a prefix with a path separator must be refused")
	}
	r.release()
	requireClean(t, s)
}

func TestRootFSReadDirIsSortedAndComplete(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	fsys := r.fs()
	for _, n := range []string{"d/c", "d/a", "d/b", "d/sub/x"} {
		f, err := fsys.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	infos, err := fsys.ReadDir("d")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, fi := range infos {
		names = append(names, fi.Name())
	}
	if strings.Join(names, ",") != "a,b,c,sub" {
		t.Fatalf("ReadDir = %v, want a,b,c,sub in order", names)
	}
	if !infos[3].IsDir() || infos[0].IsDir() {
		t.Fatal("ReadDir must report each entry's own FileInfo")
	}
	r.release()
	requireClean(t, s)
}

func TestRootFSCannotEscapeTheRequestDirectory(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	fsys := r.fs()
	base := filepath.Dir(s.privPath)
	mustWrite(t, filepath.Join(base, "outside.txt"), []byte("secret"))
	seed, err := fsys.Create("seed")
	if err != nil {
		t.Fatal(err)
	}
	_ = seed.Close()

	if f, err := fsys.Open("../../outside.txt"); err == nil {
		_ = f.Close()
		t.Fatal("a relative path out of the request directory must be refused")
	}
	if f, err := fsys.Create("../escaped"); err == nil {
		_ = f.Close()
		t.Fatal("creating outside the request directory must be refused")
	}
	if err := fsys.Rename("seed", "../escaped"); err == nil {
		t.Fatal("renaming out of the request directory must be refused")
	}
	if err := fsys.Symlink(filepath.Join(base, "outside.txt"), "lnk"); err != nil {
		t.Fatal(err)
	}
	if f, err := fsys.Open("lnk"); err == nil {
		_ = f.Close()
		t.Fatal("a symlink pointing out of the request directory must not be followed")
	}
	if _, err := os.Lstat(filepath.Join(s.privPath, "escaped")); err == nil {
		t.Fatal("nothing may have been created beside the request directory")
	}
	if b, _ := readFile(filepath.Join(base, "outside.txt")); string(b) != "secret" {
		t.Fatalf("outside file changed: %q", b)
	}
	if r.latchErr() == nil {
		t.Fatal("a path escape is latched as an I/O error")
	}
	r.release()
	requireClean(t, s)
}

func TestRootFSFaultHookSeesRootRelativeNames(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	fsys := r.fs()
	f, err := fsys.Create("objects/pack/one")
	if err != nil {
		t.Fatal(err)
	}
	type call struct{ op, name string }
	var seen []call
	s.setFaultHook(func(op, name string) error {
		seen = append(seen, call{op, name})
		return nil
	})
	if _, err := fsys.Stat("objects"); err != nil {
		t.Fatal(err)
	}
	ch, err := fsys.Chroot("objects")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Stat("pack"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	s.setFaultHook(nil)
	want := []call{{"stat", "objects"}, {"chroot", "objects"}, {"stat", "objects/pack"}, {"write", "objects/pack/one"}}
	if len(seen) != len(want) {
		t.Fatalf("hook saw %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("hook call %d = %v, want %v (names are request-root-relative)", i, seen[i], want[i])
		}
	}
	r.release()
	requireClean(t, s)
}

func TestRootFSFileHasNoPromotedWriters(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	f, err := r.fs().Create("f")
	if err != nil {
		t.Fatal(err)
	}
	var v any = f
	if _, ok := v.(io.ReaderFrom); ok {
		t.Fatal("a ReadFrom would let io.Copy write around the reservation")
	}
	if _, ok := v.(io.WriterAt); ok {
		t.Fatal("a WriteAt would write around the reservation")
	}
	if _, ok := v.(io.StringWriter); ok {
		t.Fatal("a WriteString would write around the reservation")
	}
	before := r.charged()
	n, err := io.Copy(f, bytes.NewReader(randBytes(t, 3<<20)))
	if err != nil || n != 3<<20 {
		t.Fatalf("io.Copy = %d, %v", n, err)
	}
	if got := r.charged(); got != before+3<<20 {
		t.Fatalf("io.Copy reserved %d bytes, want %d", got-before, 3<<20)
	}
	r.release()
	requireClean(t, s)
}

func putBlob(t *testing.T, st storer.EncodedObjectStorer, data []byte) plumbing.Hash {
	t.Helper()
	o := st.NewEncodedObject()
	o.SetType(plumbing.BlobObject)
	w, err := o.Writer()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	h, err := st.SetEncodedObject(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestRootFSBacksGoGitForLargeLooseAndPackedObjects reads objects larger than the large-object
// threshold back through go-git's filesystem storage: the loose one is reopened by path, and
// the packed one by packfile.file.Name(). Either fails if Name() is not root-relative.
func TestRootFSBacksGoGitForLargeLooseAndPackedObjects(t *testing.T) {
	s := newTestScratch(t)
	r := mustBegin(t, s)
	store := filesystem.NewStorageWithOptions(r.fs(), cache.NewObjectLRU(8*cache.MiByte),
		filesystem.Options{KeepDescriptors: true, LargeObjectThreshold: 1 << 20})
	r.onRelease(store)

	loose := randBytes(t, 1<<20+4096)
	looseHash := putBlob(t, store, loose)

	packed := randBytes(t, 3<<20)
	mem := memory.NewStorage()
	packedHash := putBlob(t, mem, packed)
	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, mem, false).Encode([]plumbing.Hash{packedHash}, 10); err != nil {
		t.Fatal(err)
	}
	if err := packfile.UpdateObjectStorage(store, &pack); err != nil {
		t.Fatalf("applying a pack through the adapter: %v", err)
	}

	for name, tc := range map[string]struct {
		h    plumbing.Hash
		want []byte
	}{"loose": {looseHash, loose}, "packed": {packedHash, packed}} {
		obj, err := store.EncodedObject(plumbing.BlobObject, tc.h)
		if err != nil {
			t.Fatalf("%s object: %v", name, err)
		}
		rd, err := obj.Reader()
		if err != nil {
			t.Fatalf("%s reader: %v", name, err)
		}
		got, err := io.ReadAll(rd)
		_ = rd.Close()
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("%s object read back wrong: %d bytes (want %d), %v", name, len(got), len(tc.want), err)
		}
	}

	ref := plumbing.NewHashReference("refs/heads/work", looseHash)
	if err := store.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	got, err := store.Reference("refs/heads/work")
	if err != nil || got.Hash() != looseHash {
		t.Fatalf("reference round trip = %v, %v", got, err)
	}
	if _, err := store.Reference("refs/heads/missing"); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatalf("a missing reference = %v, want ErrReferenceNotFound", err)
	}

	if err := r.latchErr(); err != nil {
		t.Fatalf("a healthy go-git session latched %v", err)
	}
	if err := r.refusalErr(); err != nil {
		t.Fatalf("a healthy go-git session was refused: %v", err)
	}
	if err := r.reconcile(); err != nil {
		t.Fatal(err)
	}
	if walked := physicalBytes(t, filepath.Join(s.privPath, r.name), true); r.charged() < walked {
		t.Fatalf("charged %d < allocated %d after reconcile", r.charged(), walked)
	}
	r.release()
	requireClean(t, s)
}
