package pushbroker

// The request's object store: go-git's filesystem storage on the request's scratch directory
// (rootfs.go), with the pack writer replaced by one that writes through the scratch
// reservation, and a fetched pack installed synchronously and only after the fetch succeeded.
//
// Why not go-git's own pack writer (dotgit.PackWriter; it creates its temporary file through
// the storage's billy filesystem, so where the bytes land is not the objection): it
// indexes the pack on a goroutine of its own while the pack is still arriving, installs a pack
// that parsed completely even when the fetch then fails, and has no cap on the object count a
// pack header declares. This writer appends to a reserved temporary file, checks the pack
// header as soon as it exists, and its Close only records the file as a pending pack.
// fetchWantedRefs installs pending packs (installPending) once FetchContext has returned nil,
// so a cut connection, a done context or an "already up to date" answer install nothing, and no
// go-git goroutine ever touches this store.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is the git packfile trailer format; it is an integrity check here, not an authenticity claim.
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

const (
	// maxFetchedObjects caps the object count a fetched pack may declare. The parser processes
	// exactly the declared count, and its per-object index metadata (measured at about 500
	// bytes per object) is memory the disk budget does not limit. The figure reuses
	// maxTerminalWalkObjects.
	maxFetchedObjects = 500_000

	packHeaderLen  = 12
	packTrailerLen = 20
	// packVerifyChunk is the read size of the whole-file trailer check in verifyPackTrailer.
	packVerifyChunk = 64 << 10

	// The request store's settings, the ones the #4910 memory evidence measured the budget with
	// (ADR-0122; changing them needs a re-measurement): descriptors are kept open
	// until release, objects above the threshold are streamed instead of read into memory, and
	// the decoded-object cache is small because the disk is the store.
	requestObjectCacheBytes = 8 * cache.MiByte
	requestLargeObject      = 1 << 20

	packDir     = "objects/pack"
	tmpPackName = "tmp_pack_"
)

// ErrFetchedPackTooLarge means a pack the forge served declares more than maxFetchedObjects
// objects. It is deterministic for that repository and refused before the pack is parsed:
// the caller maps it to busy (the R2 class), never to a stored refusal.
var ErrFetchedPackTooLarge = errors.New("pushbroker: fetched pack declares too many objects")

// requestStore is the storer go-git runs on for one request.
type requestStore struct {
	*filesystem.Storage
	req *scratchRequest

	mu      sync.Mutex
	pending []string
}

// newRequestStore builds the store on req's filesystem and registers it to be closed first at
// release.
func newRequestStore(req *scratchRequest) *requestStore {
	st := filesystem.NewStorageWithOptions(req.fs(), cache.NewObjectLRU(requestObjectCacheBytes), filesystem.Options{
		ExclusiveAccess:      false,
		KeepDescriptors:      true,
		LargeObjectThreshold: requestLargeObject,
	})
	s := &requestStore{Storage: st, req: req}
	req.onRelease(s)
	return s
}

// Close closes the storage's open pack files and forgets any pack still pending.
func (s *requestStore) Close() error {
	s.mu.Lock()
	s.pending = nil
	s.mu.Unlock()
	return s.Storage.Close()
}

// PackfileWriter returns the broker's pack writer, which go-git's fetch uses instead of the
// storage's own.
func (s *requestStore) PackfileWriter() (io.WriteCloser, error) {
	f, err := s.req.fs().TempFile(packDir, tmpPackName)
	if err != nil {
		return nil, err
	}
	return &packWriter{s: s, f: f}, nil
}

func (s *requestStore) addPending(name string) {
	s.mu.Lock()
	s.pending = append(s.pending, name)
	s.mu.Unlock()
}

// checkPackHeader refuses a pack that declares more than maxFetchedObjects objects. A header
// without the pack signature is left to the parser, which refuses it with its own error.
func checkPackHeader(h []byte) error {
	if len(h) < packHeaderLen || !bytes.Equal(h[:4], []byte("PACK")) {
		return nil
	}
	if n := binary.BigEndian.Uint32(h[8:12]); n > maxFetchedObjects {
		return fmt.Errorf("%w: %d objects declared, the cap is %d", ErrFetchedPackTooLarge, n, maxFetchedObjects)
	}
	return nil
}

// packWriter appends a fetched pack to a reserved temporary file. It embeds no *os.File and
// no billy.File: every byte goes through the file's Write, which reserves each chunk against
// both budgets first, and ReadFrom is implemented here so io.Copy cannot take a path around
// the reservation or the header check.
type packWriter struct {
	s *requestStore
	f billy.File

	hdr  [packHeaderLen]byte
	hdrN int
	n    int64
	err  error
	done bool
}

func (w *packWriter) Write(p []byte) (int, error) {
	if w.done {
		return 0, os.ErrClosed
	}
	if w.err != nil {
		return 0, w.err
	}
	if w.hdrN < packHeaderLen {
		w.hdrN += copy(w.hdr[w.hdrN:], p)
		if w.hdrN == packHeaderLen {
			if err := checkPackHeader(w.hdr[:]); err != nil {
				w.err = err
				return 0, err
			}
		}
	}
	n, err := w.f.Write(p)
	w.n += int64(n)
	if err != nil {
		w.err = err
	}
	return n, err
}

// ReadFrom copies r through Write, so the reservation and the header check apply.
func (w *packWriter) ReadFrom(r io.Reader) (int64, error) {
	buf := make([]byte, 64<<10)
	var total int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			wn, werr := w.Write(buf[:n])
			total += int64(wn)
			if werr != nil {
				return total, werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

// Close ends the pack. A pack of at least one byte whose writes and file close succeeded is
// recorded as pending, whether or not it arrived whole: the writer sees bytes, not the end of a
// transfer, so nothing is parsed, indexed or renamed here. What keeps a truncated or abandoned
// pack out of the store is that installPending runs only after FetchContext returned nil, and
// that the install's parse and trailer check refuse a pack that is not complete. An empty pack
// leaves nothing behind.
func (w *packWriter) Close() error {
	if w.done {
		return nil
	}
	w.done = true
	cerr := w.f.Close()
	switch {
	case w.n == 0:
		_ = w.s.req.fs().Remove(w.f.Name())
	case w.err == nil && cerr == nil:
		w.s.addPending(w.f.Name())
	}
	return cerr
}

// installPending installs every pending pack: it checks the header again, parses the pack
// into an index under recover, verifies the trailer, writes the .idx, renames both files to
// pack-<checksum>.{pack,idx} under objects/pack and reindexes the storage. The caller calls it
// only after FetchContext returned nil. Every read checks ctx. Validation failures are
// distinct from transport failures: none of them wraps ErrPackInvalid, which is a verdict on
// the worker's pack and not on the forge's.
func (s *requestStore) installPending(ctx context.Context) error {
	s.mu.Lock()
	names := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, name := range names {
		if err := s.install(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func installErr(err error) error {
	return fmt.Errorf("pushbroker: install fetched pack: %w", err)
}

func (s *requestStore) install(ctx context.Context, name string) error {
	fsys := s.req.fs()
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := fsys.Open(name)
	if err != nil {
		return installErr(err)
	}
	defer func() { _ = f.Close() }()

	var hdr [packHeaderLen]byte
	if n, err := f.ReadAt(hdr[:], 0); n < len(hdr) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return installErr(err)
	}
	if err := checkPackHeader(hdr[:]); err != nil {
		return err
	}

	var onBackward func()
	if h := hooksOf(s.req.s); h != nil {
		onBackward = h.backwardSeek
	}
	rs := &ctxReadSeeker{ctx: ctx, rs: f, onBackward: onBackward}
	w := new(idxfile.Writer)
	checksum, err := parsePackIndex(rs, w)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return installErr(err)
	}
	if err := verifyPackTrailer(ctx, fsys, f, checksum); err != nil {
		return err
	}
	idx, err := w.Index()
	if err != nil {
		return installErr(err)
	}

	base := fmt.Sprintf("%s/pack-%s", packDir, checksum)
	idxf, err := fsys.Create(base + ".idx")
	if err != nil {
		return installErr(err)
	}
	bw := bufio.NewWriterSize(idxf, 64<<10)
	_, err = idxfile.NewEncoder(bw).Encode(idx)
	if err == nil {
		err = bw.Flush()
	}
	if cerr := idxf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return installErr(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fsys.Rename(name, base+".pack"); err != nil {
		return installErr(err)
	}
	s.Reindex()
	return nil
}

// applyWorkerPack applies the worker's pack, which scanPackBudget already bounded, onto the
// request's store: every object is resolved (a thin pack's bases come from the objects the
// fetch installed) and written as a loose object. A parser panic becomes ErrPackInvalid: the
// pack is the worker's, so it must not take the api down. The phase ends with a reconciliation
// of the request's charge on every exit.
func applyWorkerPack(req *scratchRequest, store *requestStore, pack []byte) (err error) {
	defer func() {
		if rerr := req.endPhase("apply"); rerr != nil {
			err = ioFailure(err, rerr)
		}
	}()
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("%w: pack parser panicked: %v", ErrPackInvalid, rec)
		}
	}()
	p, err := packfile.NewParserWithStorage(packfile.NewScanner(bytes.NewReader(pack)), store)
	if err != nil {
		return err
	}
	_, err = p.Parse()
	return err
}

// parsePackIndex runs the parser over a seekable pack, feeding only the index writer, and
// turns a panic into an error: the pack is the forge's, so a parser panic must not take the
// api down.
func parsePackIndex(rs io.ReadSeeker, w *idxfile.Writer) (sum plumbing.Hash, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("pack parser panicked: %v", rec)
		}
	}()
	p, err := packfile.NewParser(packfile.NewScanner(rs), w)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return p.Parse()
}

// verifyPackTrailer checks the whole file against the checksum the parser returned. Parse
// tolerates a pack that ends exactly before its 20-byte trailer (it reads the checksum with
// io.EOF accepted), so the returned checksum must be non-zero and must be the file's last 20
// bytes. The parser never reads past the trailer it found, so that comparison alone says nothing
// about bytes after it: a valid pack, junk and the same trailer again would pass it. Git's pack
// trailer is the SHA-1 of every byte before it, so the file's bytes [0, size-20) are hashed too
// (in fixed chunks, ctx checked before each) and must equal that trailer: a file with anything
// the parser did not consume ahead of its last 20 bytes is refused as an install error.
func verifyPackTrailer(ctx context.Context, fsys billy.Filesystem, f billy.File, checksum plumbing.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if checksum.IsZero() {
		return installErr(errors.New("pack has no trailer"))
	}
	fi, err := fsys.Stat(f.Name())
	if err != nil {
		return installErr(err)
	}
	size := fi.Size()
	if size < packHeaderLen+packTrailerLen {
		return installErr(errors.New("pack is shorter than its header and trailer"))
	}
	var tail [packTrailerLen]byte
	if n, err := f.ReadAt(tail[:], size-packTrailerLen); n < len(tail) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return installErr(err)
	}
	if !bytes.Equal(tail[:], checksum[:]) {
		return installErr(errors.New("pack trailer does not match the parsed checksum"))
	}

	h := sha1.New() //nolint:gosec // G401: git pack trailer format; refusing appended bytes relies on its preimage resistance, which holds.
	buf := make([]byte, packVerifyChunk)
	end := size - packTrailerLen
	for off := int64(0); off < end; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := buf[:min(int64(len(buf)), end-off)]
		if n, err := f.ReadAt(chunk, off); n < len(chunk) {
			if err == nil || errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return installErr(err)
		}
		_, _ = h.Write(chunk) // a hash.Hash never fails to write
		off += int64(len(chunk))
	}
	if !bytes.Equal(h.Sum(nil), tail[:]) {
		return installErr(errors.New("pack trailer is not the SHA-1 of the pack's contents"))
	}
	return nil
}

// ctxReadSeeker checks ctx on every Read and Seek, so a cancelled request stops reading the
// pack at the next call. It tracks its own offset to tell a backward seek (the parser's
// delta-resolution phase) for the test seam.
type ctxReadSeeker struct {
	ctx        context.Context
	rs         io.ReadSeeker
	pos        int64
	onBackward func()
}

func (c *ctxReadSeeker) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.rs.Read(p)
	c.pos += int64(n)
	return n, err
}

func (c *ctxReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.onBackward != nil && whence == io.SeekStart && offset < c.pos {
		c.onBackward()
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
	}
	pos, err := c.rs.Seek(offset, whence)
	if err == nil {
		c.pos = pos
	}
	return pos, err
}
