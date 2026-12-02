package pushbroker

// The request store (issue #4910 D4): how a fetched pack is received, validated and installed on
// the disk scratch, and what the store can read back afterwards.

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is the git object id, not a security primitive.
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/uuid"
)

// storeRig is a request store on a Scratch with a repository and an "origin" remote, the pieces
// fetchWantedRefs works on.
type storeRig struct {
	s      *Scratch
	req    *scratchRequest
	store  *requestStore
	repo   *git.Repository
	remote *git.Remote
}

func newStoreRig(t *testing.T, s *Scratch, url string) *storeRig {
	t.Helper()
	req := mustBegin(t, s)
	t.Cleanup(req.release)
	store := newRequestStore(req)
	repo, err := git.Init(store, nil)
	if err != nil {
		t.Fatalf("git.Init on the request store: %v", err)
	}
	remote, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url}})
	if err != nil {
		t.Fatalf("CreateRemote on the request store: %v", err)
	}
	return &storeRig{s: s, req: req, store: store, repo: repo, remote: remote}
}

func (g *storeRig) dir() string { return filepath.Join(g.s.privPath, g.req.name) }

var wantMain = map[string]string{"refs/heads/main": "refs/remotes/origin/main"}

func (g *storeRig) fetchMain(ctx context.Context) (map[string]bool, error) {
	return fetchWantedRefs(ctx, g.remote, nil, g.store, wantMain)
}

// packEntries lists the files under objects/pack of the request.
func (g *storeRig) packEntries(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(g.dir(), "objects", "pack"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func hasSuffixIn(names []string, suffix string) int {
	n := 0
	for _, name := range names {
		if strings.HasSuffix(name, suffix) {
			n++
		}
	}
	return n
}

// packObjectTypes returns the type of every object of a pack, so a test can assert that the pack
// it hands the parser carries deltas.
func packObjectTypes(t *testing.T, pack []byte) []plumbing.ObjectType {
	t.Helper()
	sc := packfile.NewScanner(bytes.NewReader(pack))
	_, n, err := sc.Header()
	if err != nil {
		t.Fatalf("pack header: %v", err)
	}
	var out []plumbing.ObjectType
	for i := uint32(0); i < n; i++ {
		h, err := sc.NextObjectHeader()
		if err != nil {
			t.Fatalf("object header %d: %v", i, err)
		}
		out = append(out, h.Type)
		if _, _, err := sc.NextObject(io.Discard); err != nil {
			t.Fatalf("object %d: %v", i, err)
		}
	}
	return out
}

func requireDeltas(t *testing.T, pack []byte) {
	t.Helper()
	for _, ty := range packObjectTypes(t, pack) {
		if ty == plumbing.OFSDeltaObject || ty == plumbing.REFDeltaObject {
			return
		}
	}
	t.Fatal("the test pack carries no delta object; the delta path is not being exercised")
}

// deltaScenario is an origin whose main holds two near-identical large files, so the pack a
// worker builds for the next commit (and git's own pack of the tip) deltifies one against the
// other.
func deltaScenario(t *testing.T) (f *pubFix, base, tip string, pack []byte) {
	t.Helper()
	f = newPubFix(t)
	body := func(marker string) []byte {
		var b strings.Builder
		fmt.Fprintf(&b, "marker: %s\n", marker)
		for i := 0; i < 3000; i++ {
			fmt.Fprintf(&b, "line %d: the quick brown fox jumps over the lazy dog\n", i)
		}
		return []byte(b.String())
	}
	base = f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	f.commit("big.txt", body("one"), "v1")
	tip = f.commit("big.txt", body("two"), "v2")
	pack = f.pack(tip, base)
	requireDeltas(t, pack)
	return f, base, tip, pack
}

// The pack a fetch receives is only recorded while it arrives; FetchContext returning nil is
// what installs it, as pack-<checksum>.{pack,idx} under objects/pack.
func TestFetchedPackIsInstalledAfterASuccessfulFetch(t *testing.T) {
	f := newPubFix(t)
	f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	s := newTestScratch(t)
	g := newStoreRig(t, s, f.url())

	fetched, err := g.fetchMain(context.Background())
	if err != nil || !fetched["refs/remotes/origin/main"] || len(fetched) != 1 {
		t.Fatalf("fetch = %v, %v; want exactly refs/remotes/origin/main requested", fetched, err)
	}
	names := g.packEntries(t)
	if hasSuffixIn(names, ".pack") != 1 || hasSuffixIn(names, ".idx") != 1 {
		t.Fatalf("objects/pack = %v, want one installed pack and its index", names)
	}
	for _, n := range names {
		if strings.HasPrefix(n, tmpPackName) {
			t.Fatalf("temporary pack %s left behind", n)
		}
	}
	ref, err := g.repo.Reference("refs/remotes/origin/main", true)
	if err != nil {
		t.Fatalf("the fetched ref must resolve: %v", err)
	}
	if _, err := object.GetCommit(g.repo.Storer, ref.Hash()); err != nil {
		t.Fatalf("the fetched commit must be readable from the installed pack: %v", err)
	}
	g.req.release()
	requireReleased(t, s)
}

// A fetch that did not return nil installs nothing: a done context, "already up to date" and an
// empty remote are all handled before installPending is reached, and a pack that was received but
// never installed stays a temporary file that the release removes.
func TestNothingIsInstalledWhenTheFetchDoesNotSucceed(t *testing.T) {
	f := newPubFix(t)
	base := f.commit("a.txt", []byte("base\n"), "base")
	f.pushMain()
	tip := f.commit("b.txt", []byte("more\n"), "more")
	s := newTestScratch(t)

	t.Run("a done context", func(t *testing.T) {
		g := newStoreRig(t, s, f.url())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := g.fetchMain(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("fetch = %v, want context.Canceled", err)
		}
		if n := hasSuffixIn(g.packEntries(t), ".pack"); n != 0 {
			t.Fatalf("a done context installed %d pack(s)", n)
		}
		g.req.release()
	})
	t.Run("a pack that arrived and was never installed", func(t *testing.T) {
		g := newStoreRig(t, s, f.url())
		w, err := g.store.PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, bytes.NewReader(f.pack(tip, base))); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		names := g.packEntries(t)
		if hasSuffixIn(names, ".pack") != 0 || hasSuffixIn(names, ".idx") != 0 || len(names) != 1 || !strings.HasPrefix(names[0], tmpPackName) {
			t.Fatalf("objects/pack = %v: closing the writer must leave only the temporary pack", names)
		}
		g.req.release()
	})
	t.Run("already up to date", func(t *testing.T) {
		g := newStoreRig(t, s, f.url())
		if _, err := g.fetchMain(context.Background()); err != nil {
			t.Fatal(err)
		}
		before := g.packEntries(t)
		fetched, err := g.fetchMain(context.Background())
		if err != nil || !fetched["refs/remotes/origin/main"] {
			t.Fatalf("second fetch = %v, %v; want success with the ref requested", fetched, err)
		}
		if after := g.packEntries(t); !reflect.DeepEqual(before, after) {
			t.Fatalf("objects/pack changed on an up-to-date fetch: %v -> %v", before, after)
		}
		g.req.release()
	})
	t.Run("an empty remote", func(t *testing.T) {
		empty := newPubFix(t)
		g := newStoreRig(t, s, empty.url())
		fetched, err := g.fetchMain(context.Background())
		if err != nil || len(fetched) != 0 {
			t.Fatalf("fetch of an empty remote = %v, %v; want no refs and no error", fetched, err)
		}
		if n := hasSuffixIn(g.packEntries(t), ".pack"); n != 0 {
			t.Fatalf("an empty remote installed %d pack(s)", n)
		}
		g.req.release()
	})
	requireReleased(t, s)
}

// The header check counts bytes across writes, and ReadFrom is the same path as Write.
func TestPackWriterRefusesTooManyObjectsAcrossWritesAndThroughReadFrom(t *testing.T) {
	header := func(count uint32) []byte {
		h := make([]byte, packHeaderLen)
		copy(h, "PACK")
		binary.BigEndian.PutUint32(h[4:], 2)
		binary.BigEndian.PutUint32(h[8:], count)
		return h
	}
	newWriter := func(t *testing.T) (*packWriter, *storeRig) {
		t.Helper()
		g := newStoreRig(t, newTestScratch(t), "file:///nonexistent")
		w, err := g.store.PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		return w.(*packWriter), g
	}
	size := func(t *testing.T, g *storeRig, w *packWriter) int64 {
		t.Helper()
		fi, err := os.Stat(filepath.Join(g.dir(), filepath.FromSlash(w.f.Name())))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}

	t.Run("exactly the cap is accepted", func(t *testing.T) {
		w, g := newWriter(t)
		if _, err := w.Write(header(maxFetchedObjects)); err != nil {
			t.Fatalf("a header declaring %d objects must pass: %v", maxFetchedObjects, err)
		}
		if size(t, g, w) != packHeaderLen {
			t.Fatal("the accepted header must be written")
		}
	})
	t.Run("one over the cap is refused before anything is written", func(t *testing.T) {
		w, g := newWriter(t)
		if _, err := w.Write(header(maxFetchedObjects + 1)); !errors.Is(err, ErrFetchedPackTooLarge) {
			t.Fatalf("Write = %v, want ErrFetchedPackTooLarge", err)
		}
		if got := size(t, g, w); got != 0 {
			t.Fatalf("a refused header wrote %d bytes", got)
		}
		if _, err := w.Write([]byte("more")); !errors.Is(err, ErrFetchedPackTooLarge) {
			t.Fatalf("a later Write = %v, want the same error (sticky)", err)
		}
	})
	t.Run("a header split across writes is checked once its 12th byte arrives", func(t *testing.T) {
		w, g := newWriter(t)
		h := header(maxFetchedObjects + 1)
		var err error
		for i := 0; i < len(h) && err == nil; i++ {
			_, err = w.Write(h[i : i+1])
		}
		if !errors.Is(err, ErrFetchedPackTooLarge) {
			t.Fatalf("byte-wise Write = %v, want ErrFetchedPackTooLarge at the 12th byte", err)
		}
		if got := size(t, g, w); got != packHeaderLen-1 {
			t.Fatalf("written = %d, want the 11 bytes that arrived before the header was complete", got)
		}
	})
	// A *bytes.Reader implements io.WriterTo, so io.Copy from it never calls ReadFrom. Hiding
	// the source behind a type that only reads is what makes io.Copy take the ReadFrom path the
	// fetch itself takes (go-git copies a network stream into the pack writer).
	readerOnly := func(b []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(b)} }
	t.Run("io.Copy cannot take a path around the check", func(t *testing.T) {
		w, g := newWriter(t)
		body := append(header(maxFetchedObjects+1), make([]byte, 1<<20)...)
		n, err := io.Copy(w, readerOnly(body))
		if !errors.Is(err, ErrFetchedPackTooLarge) || n != 0 {
			t.Fatalf("io.Copy = %d, %v; want 0 bytes and ErrFetchedPackTooLarge", n, err)
		}
		if got := size(t, g, w); got != 0 {
			t.Fatalf("a refused pack wrote %d bytes", got)
		}
	})
	t.Run("io.Copy reserves every byte against the request budget", func(t *testing.T) {
		s := newTestScratch(t, func(c *ScratchConfig) { c.TotalBytes, c.RequestBytes = 8<<20, 256<<10 })
		g := newStoreRig(t, s, "file:///nonexistent")
		w, err := g.store.PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		pw := w.(*packWriter)
		body := append(header(1), make([]byte, 4<<20)...)
		before := s.Used()
		n, err := io.Copy(pw, readerOnly(body))
		if !errors.Is(err, ErrScratchRequestBudget) {
			t.Fatalf("io.Copy = %d, %v; want ErrScratchRequestBudget", n, err)
		}
		if got := size(t, g, pw); got != n || got > 256<<10 {
			t.Fatalf("file size %d, copied %d; nothing may be written past the budget (256 KiB)", got, n)
		}
		if s.Used()-before > 256<<10 {
			t.Fatalf("Used grew by %d bytes, more than the request budget", s.Used()-before)
		}
		if err := pw.Close(); err != nil {
			t.Fatal(err)
		}
		if g.store.pendingLen() != 0 {
			t.Fatal("a refused pack must not be recorded as pending")
		}
	})
	t.Run("the writer embeds nothing that could write around the reservation", func(t *testing.T) {
		rt := reflect.TypeOf(packWriter{})
		for i := range rt.NumField() {
			if rt.Field(i).Anonymous {
				t.Fatalf("packWriter embeds %s; a promoted method (ReadFrom, WriteAt, WriteString) could bypass the reservation", rt.Field(i).Type)
			}
		}
	})
}

func (s *requestStore) pendingLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// installPending checks the header again: bytes that reached the temporary file around the
// writer must not get past it.
func TestInstallPendingChecksTheHeaderAgain(t *testing.T) {
	_, _, _, pack := deltaScenario(t)
	s := newTestScratch(t)
	g := newStoreRig(t, s, "file:///nonexistent")
	w, err := g.store.PackfileWriter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(w, bytes.NewReader(pack)); err != nil {
		t.Fatal(err)
	}
	name := w.(*packWriter).f.Name()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// Behind the writer's back, through the raw directory.
	f, err := os.OpenFile(filepath.Join(g.dir(), filepath.FromSlash(name)), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], maxFetchedObjects+1)
	if _, err := f.WriteAt(count[:], 8); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	if err := g.store.installPending(context.Background()); !errors.Is(err, ErrFetchedPackTooLarge) {
		t.Fatalf("installPending = %v, want ErrFetchedPackTooLarge from the second header check", err)
	}
	g.req.release()
	requireClean(t, s)
}

// A cancel that lands when delta resolution starts (the first backward Seek of the parser) must
// not be followed by a single successful read of the pack: every Read and Seek checks the context.
func TestInstallCancelledAtTheFirstBackwardSeekReadsNothingMore(t *testing.T) {
	_, _, _, pack := deltaScenario(t)

	record := func(t *testing.T, cancelAtBackwardSeek bool) (backward int, readsAfterCancel int, installErr error) {
		t.Helper()
		s := newTestScratch(t)
		g := newStoreRig(t, s, "file:///nonexistent")
		w, err := g.store.PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, bytes.NewReader(pack)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var cancelled atomic.Bool
		s.setBackwardSeekHook(func() {
			backward++
			if cancelAtBackwardSeek && cancelled.CompareAndSwap(false, true) {
				cancel()
			}
		})
		s.setFaultHook(func(op, name string) error {
			if (op == "read" || op == "readat") && cancelled.Load() {
				readsAfterCancel++
			}
			return nil
		})
		installErr = g.store.installPending(ctx)
		g.req.release()
		requireClean(t, s)
		return backward, readsAfterCancel, installErr
	}

	if backward, _, err := record(t, false); err != nil || backward == 0 {
		t.Fatalf("control: install = %v with %d backward seek(s); the pack must install and resolution must seek backward", err, backward)
	}
	backward, reads, err := record(t, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("install = %v, want context.Canceled", err)
	}
	if backward != 1 {
		t.Fatalf("backward seeks = %d, want the parse to stop at the first one", backward)
	}
	if reads != 0 {
		t.Fatalf("%d read(s) of the pack succeeded after the cancel", reads)
	}
}

// The scanner takes the seekable path (random access for delta resolution) only when its reader
// is an io.ReadSeeker; a wrapper that dropped Seek would make the parser refuse every pack.
func TestInstallReaderKeepsTheScannerSeekable(t *testing.T) {
	rs := &ctxReadSeeker{ctx: context.Background(), rs: bytes.NewReader(nil)}
	if !packfile.NewScanner(rs).IsSeekable {
		t.Fatal("the install reader must keep the scanner seekable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rs = &ctxReadSeeker{ctx: ctx, rs: bytes.NewReader([]byte("data"))}
	if _, err := rs.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after cancel = %v", err)
	}
	if _, err := rs.Seek(0, io.SeekStart); !errors.Is(err, context.Canceled) {
		t.Fatalf("Seek after cancel = %v", err)
	}
}

// A panic anywhere in the parser is an error of that call, never a crash of the api.
func TestParserPanicsBecomeErrors(t *testing.T) {
	_, _, _, pack := deltaScenario(t)

	t.Run("while installing a fetched pack", func(t *testing.T) {
		s := newTestScratch(t)
		g := newStoreRig(t, s, "file:///nonexistent")
		w, err := g.store.PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, bytes.NewReader(pack)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		s.setFaultHook(func(op, _ string) error {
			if op == "read" {
				panic("injected parser panic")
			}
			return nil
		})
		err = g.store.installPending(context.Background())
		if err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Fatalf("installPending = %v, want an error naming the panic", err)
		}
		s.setFaultHook(nil)
		g.req.release()
		requireClean(t, s)
	})
	t.Run("while applying the worker pack the panic is ErrPackInvalid", func(t *testing.T) {
		s := newTestScratch(t)
		g := newStoreRig(t, s, "file:///nonexistent")
		s.setFaultHook(func(op, _ string) error {
			if op == "openfile" {
				panic("injected parser panic")
			}
			return nil
		})
		err := applyWorkerPack(g.req, g.store, pack)
		if !errors.Is(err, ErrPackInvalid) || !strings.Contains(err.Error(), "panicked") {
			t.Fatalf("applyWorkerPack = %v, want ErrPackInvalid naming the panic", err)
		}
		s.setFaultHook(nil)
		g.req.release()
		requireClean(t, s)
	})
}

// A fetched object above the large-object threshold is read by REOPENING the pack file by its
// Name(), so the store must hand go-git root-relative names. Both objects below come from the
// fetched base pack (the worker's own objects are loose and read by path): a blob over 1 MiB and a
// tree over 1 MiB (about 30,000 entries).
func TestLargeObjectsFromTheFetchedPackAreReadThroughTheStore(t *testing.T) {
	f := newPubFix(t)
	blob := randBytes(t, 2<<20)
	const entries = 30000
	small := strings.TrimSpace(pubGitIn(t, f.work, []byte("small\n"), "hash-object", "-w", "--stdin"))
	big := strings.TrimSpace(pubGitIn(t, f.work, blob, "hash-object", "-w", "--stdin"))
	var in strings.Builder
	fmt.Fprintf(&in, "100644 blob %s\tbig.bin\n", big)
	for i := range entries {
		fmt.Fprintf(&in, "100644 blob %s\tfile-%06d.txt\n", small, i)
	}
	tree := strings.TrimSpace(pubGitIn(t, f.work, []byte(in.String()), "mktree"))
	commit := f.git("commit-tree", tree, "-m", "big")
	f.git("push", "origin", commit+":refs/heads/main")

	s := newTestScratch(t)
	g := newStoreRig(t, s, f.url())
	if _, err := g.fetchMain(context.Background()); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	entriesOnDisk, err := os.ReadDir(filepath.Join(g.dir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entriesOnDisk {
		if e.Name() != "info" && e.Name() != "pack" {
			t.Fatalf("objects/%s exists: the objects under test must come from the fetched pack, not from loose files", e.Name())
		}
	}

	b, err := object.GetBlob(g.repo.Storer, plumbing.NewHash(big))
	if err != nil {
		t.Fatalf("GetBlob: %v", err)
	}
	if b.Size <= requestLargeObject {
		t.Fatalf("blob size %d is not above the large-object threshold %d", b.Size, requestLargeObject)
	}
	r, err := b.Reader()
	if err != nil {
		t.Fatalf("blob reader: %v", err)
	}
	h := sha1.New() //nolint:gosec // G401: git blob id check, not a security primitive.
	_, _ = fmt.Fprintf(h, "blob %d\x00", b.Size)
	n, err := io.Copy(h, r)
	_ = r.Close()
	if err != nil || n != int64(len(blob)) {
		t.Fatalf("read %d bytes of the large blob: %v", n, err)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != big {
		t.Fatalf("large blob content hashes to %s, want %s", got, big)
	}

	tr, err := object.GetTree(g.repo.Storer, plumbing.NewHash(tree))
	if err != nil {
		t.Fatalf("GetTree: %v", err)
	}
	if len(tr.Entries) != entries+1 {
		t.Fatalf("tree has %d entries, want %d", len(tr.Entries), entries+1)
	}
	if sz, err := g.repo.Storer.EncodedObjectSize(plumbing.NewHash(tree)); err != nil || sz <= requestLargeObject {
		t.Fatalf("tree size = %d, %v; want above the large-object threshold %d", sz, err, requestLargeObject)
	}
	g.req.release()
	requireReleased(t, s)
}

// The real fetch path over HTTP against a hostile or broken forge. Every case ends the same
// way: an error from Publish, nothing installed, no receive-pack, nothing left in the scratch.
func TestPublishRefusesAFetchedPackThatIsCutCorruptOrTooBig(t *testing.T) {
	cases := []struct {
		name string
		// respond answers the upload-pack POST.
		respond func(t *testing.T, w http.ResponseWriter, body []byte, hdr http.Header, code int)
		check   func(t *testing.T, err error)
	}{
		{
			name: "a complete pack and then a cut connection",
			respond: func(t *testing.T, w http.ResponseWriter, body []byte, hdr http.Header, code int) {
				// Everything but the closing flush, with the full length declared: the pack is
				// whole and valid, and the connection ends before the response does.
				cut := body[:len(body)-len("0000")]
				for k, v := range hdr {
					w.Header()[k] = v
				}
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				w.WriteHeader(code)
				_, _ = w.Write(cut)
			},
			check: func(t *testing.T, err error) {
				if errors.Is(err, ErrFetchedPackTooLarge) || errors.Is(err, ErrPackInvalid) {
					t.Fatalf("err = %v; a transport failure is neither a size refusal nor a verdict on the worker's pack", err)
				}
				if !strings.Contains(err.Error(), "pushbroker: fetch: ") {
					t.Fatalf("err = %v, want the fetch error", err)
				}
			},
		},
		{
			name:    "a pack without its trailer",
			respond: rewriteWith(func(pack []byte) []byte { return pack[:len(pack)-20] }),
			check:   wantInstallError,
		},
		{
			name: "a pack with a corrupted object",
			respond: rewriteWith(func(pack []byte) []byte {
				out := bytes.Clone(pack)
				out[len(out)/2] ^= 0xff
				return out
			}),
			check: wantInstallError,
		},
		{
			// The parser reads the 20 bytes after the last object as the trailer and never looks
			// further, so a valid pack followed by junk and by the same trailer again ends in the
			// trailer it parsed. Only the hash of the whole file tells the two apart.
			name: "a valid pack, then junk, then the same trailer again",
			respond: rewriteWith(func(pack []byte) []byte {
				trailer := pack[len(pack)-packTrailerLen:]
				out := bytes.Clone(pack)
				out = append(out, bytes.Repeat([]byte("junk after the pack, never parsed\n"), 64)...)
				return append(out, trailer...)
			}),
			check: wantInstallError,
		},
		{
			name: "a pack that declares one object more than it carries",
			respond: rewriteWith(func(pack []byte) []byte {
				out := bytes.Clone(pack)
				binary.BigEndian.PutUint32(out[8:], binary.BigEndian.Uint32(out[8:])+1)
				return out
			}),
			check: wantInstallError,
		},
		{
			name: "a pack that declares more objects than the cap",
			respond: rewriteWith(func(pack []byte) []byte {
				out := bytes.Clone(pack)
				binary.BigEndian.PutUint32(out[8:], maxFetchedObjects+1)
				return out
			}),
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrFetchedPackTooLarge) {
					t.Fatalf("err = %v, want ErrFetchedPackTooLarge", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := newPubScenario(t)
			s := newTestScratch(t)
			origin := sc.f.serveHTTP(func(w http.ResponseWriter, r *http.Request, inner http.Handler) bool {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
					return false
				}
				rec := recorded(inner, r)
				tc.respond(t, w, rec.Body.Bytes(), rec.Header(), rec.Code)
				return true
			})
			// What the install must never reach: no pack or index is created or renamed into place,
			// and when the header alone decides, nothing of the pack is even read back.
			var installed, readBack atomic.Int64
			s.setFaultHook(func(op, name string) error {
				switch {
				case op == "rename" && strings.HasPrefix(name, "objects/pack/tmp_pack_"):
					installed.Add(1)
				case op == "openfile" && strings.HasSuffix(name, ".idx"):
					installed.Add(1)
				case (op == "read" || op == "readat") && strings.HasPrefix(name, "objects/pack/tmp_pack_"):
					readBack.Add(1)
				}
				return nil
			})
			res, err := Publish(context.Background(), sc.opts(origin.url(sc.f), s))
			if err == nil {
				t.Fatalf("Publish = %+v; a bad fetched pack must fail the publish", res)
			}
			tc.check(t, err)
			if installed.Load() != 0 {
				t.Fatalf("%d pack/index installation step(s) ran for a pack that must install nothing", installed.Load())
			}
			if strings.Contains(tc.name, "more objects than the cap") && readBack.Load() != 0 {
				t.Fatalf("the pack was read back %d time(s); the cap must refuse it before parsing", readBack.Load())
			}
			if got := origin.recvPOSTs.Load(); got != 0 {
				t.Fatalf("receive-pack POSTs = %d, want none", got)
			}
			if got := sc.f.originRef(pubCheckpoint); got != sc.c1 {
				t.Fatalf("origin checkpoint = %q, want it untouched at %s", got, sc.c1)
			}
			requireReleased(t, s)
		})
	}
}

// rewriteWith answers the upload-pack POST with the recorded response carrying mutate's pack.
func rewriteWith(mutate func(pack []byte) []byte) func(t *testing.T, w http.ResponseWriter, body []byte, hdr http.Header, code int) {
	return func(t *testing.T, w http.ResponseWriter, body []byte, hdr http.Header, code int) {
		t.Helper()
		out := rewriteServedPack(t, body, mutate)
		for k, v := range hdr {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(code)
		_, _ = w.Write(out)
	}
}

// wantInstallError checks that a pack that failed validation says so, and that the failure is
// not dressed up as a verdict on the worker's pack (ErrPackInvalid) or as a size refusal.
func wantInstallError(t *testing.T, err error) {
	t.Helper()
	if !strings.Contains(err.Error(), "install fetched pack") {
		t.Fatalf("err = %v, want an install (validation) error", err)
	}
	if errors.Is(err, ErrPackInvalid) || errors.Is(err, ErrFetchedPackTooLarge) {
		t.Fatalf("err = %v; a bad fetched pack is the forge's, not ErrPackInvalid or the size cap", err)
	}
}

// Goroutines go-git or the install started must be gone once the calls have returned: a
// request leaves no goroutine behind, on success, on a refusal or after a cancel.
func TestPublishAndPrepareLeaveNoGoroutinesBehind(t *testing.T) {
	sc := newPubScenario(t)
	s := newTestScratch(t)
	prep := func(ctx context.Context) {
		p, err := PrepareHeldPack(ctx, HeldPackOptions{
			CloneURL: sc.f.url(), RunID: uuid.New(), Generation: 1, Branch: "main", DefaultBranch: "main",
			Tip: sc.tip, Pack: sc.f.pack(sc.tip, sc.base), Scratch: s,
		})
		p.Close()
		_ = err
	}
	round := func() {
		_, _ = Publish(context.Background(), sc.opts(sc.f.url(), s))
		prep(context.Background())
		bad := sc.opts(sc.f.url(), s)
		bad.DeclaredTip = strings.Repeat("1", 40)
		_, _ = Publish(context.Background(), bad)
		ctx, cancel := context.WithCancel(context.Background())
		o := sc.opts(sc.f.url(), s)
		o.OnFetched = func(FetchReport) { cancel() }
		_, _ = Publish(ctx, o)
		cancel()
	}
	round() // warm up: lazily started runtime and transport goroutines belong to the baseline
	time.Sleep(300 * time.Millisecond)
	baseline := runtime.NumGoroutine()
	for range 3 {
		round()
	}
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseline {
		buf := make([]byte, 1<<16)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("goroutines = %d, baseline %d: the requests left goroutines behind\n%s", got, baseline, buf)
	}
	requireReleased(t, s)
}
