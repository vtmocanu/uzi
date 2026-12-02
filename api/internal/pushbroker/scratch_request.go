package pushbroker

// One request's slice of the scratch: its directory and root handle, its charge against the
// request and process budgets, the handles it must close, and the I/O-error latch.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"sync"

	"github.com/go-git/go-billy/v5"
)

// scratchRequest is one publish's scratch directory. Its lifetime is begin() to release():
// go-git runs on fs(), the writers reserve through reserve(), the phases end with
// reconcile(), and release() closes every handle and removes the directory.
type scratchRequest struct {
	s    *Scratch
	name string
	id   fileID
	root *os.Root
	fsys *rootFS

	// charge and sealed are guarded by s.mu (the accounting mutex). A sealed request takes
	// no more reservations: release has fixed the charge it hands to its cleanup entry.
	charge int64
	sealed bool

	// rmu guards everything below. Nothing takes s.mu while holding it.
	rmu       sync.Mutex
	releasing bool
	files     map[*scratchFile]struct{}
	roots     []*os.Root
	closers   []io.Closer
	// latched is the first I/O error the latch recorded; refusal is the first budget or
	// ENOSPC refusal.
	latched error
	refusal error

	once sync.Once
}

// begin starts a request: it reserves one allocation unit against both budgets, makes the
// req-<32 hex> directory through the private root, records its identity and opens it as the
// request's own root. A failure leaves nothing charged unless the directory could not be
// verified gone, in which case a begin entry holds the unit until the loop confirms removal.
func (s *Scratch) begin() (*scratchRequest, error) {
	if s.initErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrScratchIO, s.initErr)
	}
	ops := s.ops()

	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: scratch is closed", ErrScratchIO)
	case s.degraded:
		s.mu.Unlock()
		return nil, ErrScratchDegraded
	case s.unit > s.reqBudget:
		s.mu.Unlock()
		return nil, ErrScratchRequestBudget
	case s.used+s.unit > s.totalBudget:
		s.mu.Unlock()
		return nil, ErrScratchExhausted
	}
	s.used += s.unit
	s.mu.Unlock()

	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		s.unreserve(s.unit)
		return nil, fmt.Errorf("%w: %w", ErrScratchIO, err)
	}
	name := scratchReqPrefix + hex.EncodeToString(rnd[:])
	e := &retryEntry{kind: kindBegin, req: name, charge: s.unit}

	if err := ops.mkdir(s.root, name, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Nothing was created: release the reservation, remove and queue nothing.
			s.unreserve(s.unit)
			return nil, fmt.Errorf("%w: %w", ErrScratchIO, err)
		}
		_ = s.removeVerified(e, false)
		return nil, scratchClass(err)
	}

	fi, err := ops.lstat(s.root, name)
	if err == nil {
		if id, ok := fileIDOf(fi); ok {
			e.id, e.hasID = id, true
		}
		if !fi.Mode().IsDir() {
			err = errCleanupNotRemovable
		}
	}
	if err != nil {
		_ = s.removeVerified(e, false)
		return nil, scratchClass(err)
	}

	rr, err := ops.openRoot(s.root, name)
	if err != nil {
		_ = s.removeVerified(e, false)
		return nil, scratchClass(err)
	}
	ri, err := rr.Stat(".")
	if err != nil || !e.id.matches(ri) {
		_ = rr.Close()
		if err == nil {
			err = errCleanupNotRemovable
		}
		_ = s.removeVerified(e, false)
		return nil, scratchClass(err)
	}

	r := &scratchRequest{s: s, name: name, id: e.id, root: rr, charge: s.unit}
	r.fsys = &rootFS{req: r, root: rr}
	return r, nil
}

// unreserve returns a reservation of a begin() that created nothing.
func (s *Scratch) unreserve(n int64) {
	s.mu.Lock()
	s.used -= n
	s.mu.Unlock()
}

// scratchClass maps an OS error from request setup to the sentinel the caller branches on.
func scratchClass(err error) error {
	if isNoSpace(err) {
		return fmt.Errorf("%w: %w", ErrScratchExhausted, err)
	}
	return fmt.Errorf("%w: %w", ErrScratchIO, err)
}

// fs is the billy filesystem go-git runs on: the request's directory is its root.
func (r *scratchRequest) fs() billy.Filesystem { return r.fsys }

// charged returns the bytes this request currently holds.
func (r *scratchRequest) charged() int64 {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return r.charge
}

// reserve takes n bytes against BOTH the request budget and the process total under the
// accounting mutex. A reservation that would exceed either is refused (ErrScratchRequestBudget
// or ErrScratchExhausted) and changes nothing; the caller must then write nothing.
func (r *scratchRequest) reserve(n int64) error {
	if n <= 0 {
		return nil
	}
	s := r.s
	s.mu.Lock()
	var err error
	switch {
	case r.sealed:
		err = os.ErrClosed
	case r.charge+n > s.reqBudget:
		err = ErrScratchRequestBudget
	case s.used+n > s.totalBudget:
		err = ErrScratchExhausted
	default:
		r.charge += n
		s.used += n
	}
	s.mu.Unlock()
	if errors.Is(err, ErrScratchRequestBudget) || errors.Is(err, ErrScratchExhausted) {
		r.noteRefusal(err)
	}
	return err
}

// reserveCreate reserves one measured allocation unit, the cost of creating a file or a
// directory.
func (r *scratchRequest) reserveCreate() error { return r.reserve(r.s.unit) }

// reconcile ends a phase: the charge becomes max(charge, walked st_blocks*512 of the request
// directory). It is never lowered, and a charge raised past a budget stays raised until release's
// verified cleanup gives it back. A failed walk raises the charge to the full request budget and
// returns ErrScratchIO, so the request fails pre-send. A walk that raises the charge within both
// budgets returns nil. After the walk the result is a refusal, like a refused reservation, when the
// request's charge is over its own budget (ErrScratchRequestBudget), or else when this walk raised
// the charge and found the process total over (ErrScratchExhausted), whichever request's charge
// pushed it there: a reservation made at that moment would be refused the same way. It is recorded
// with noteRefusal, and the caller must then send nothing.
func (r *scratchRequest) reconcile() error {
	s := r.s
	s.mu.Lock()
	sealed := r.sealed
	s.mu.Unlock()
	if sealed {
		return nil
	}
	walked, err := r.walked(false)
	s.mu.Lock()
	if r.sealed {
		s.mu.Unlock()
		return nil
	}
	if err != nil {
		if r.charge < s.reqBudget {
			s.used += s.reqBudget - r.charge
			r.charge = s.reqBudget
		}
		s.mu.Unlock()
		return fmt.Errorf("%w: reconciliation walk failed: %w", ErrScratchIO, err)
	}
	raised := walked > r.charge
	if raised {
		s.used += walked - r.charge
		r.charge = walked
	}
	// The process total is judged only when this walk raised the charge: a request whose walk found
	// nothing beyond its reservations is not refused for the total. One that did is refused when the
	// total is over, even if another request's charge put it there.
	var refusal error
	switch {
	case r.charge > s.reqBudget:
		refusal = ErrScratchRequestBudget
	case raised && s.used > s.totalBudget:
		refusal = ErrScratchExhausted
	}
	s.mu.Unlock()
	if refusal != nil {
		r.noteRefusal(refusal)
	}
	return refusal
}

// walked returns the bytes allocated under the request directory (st_blocks*512), the
// directory itself included unless regularOnly. Tests use it with regularOnly to check the
// charge covers every regular file before a phase reconciles.
func (r *scratchRequest) walked(regularOnly bool) (int64, error) {
	return r.s.ops().walkRequest(r.root, regularOnly)
}

// latchErr returns the first OS error the I/O latch recorded, or nil. The deferred check of
// every pre-send return reads it.
func (r *scratchRequest) latchErr() error {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	return r.latched
}

// refusalErr returns the first budget or out-of-space refusal this request saw, or nil. A
// caller can consult it after a phase to catch a refusal the library it ran swallowed.
func (r *scratchRequest) refusalErr() error {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	return r.refusal
}

func (r *scratchRequest) noteRefusal(err error) {
	r.rmu.Lock()
	if r.refusal == nil {
		r.refusal = err
	}
	r.rmu.Unlock()
}

// observe classifies an error an OS call returned and returns the error the adapter should
// hand back. Budget refusals and ENOSPC/EDQUOT are recorded as refusals (ENOSPC comes back
// as ErrScratchExhausted joined with the OS error); not-exist, exist (ENOTEMPTY included)
// and io.EOF from a read are the normal answers of a probing caller and pass untouched;
// everything else (EIO, EMFILE, EACCES, EROFS, ENOTDIR, ENAMETOOLONG, path escapes) latches
// the first one. Observation stops once release begins.
func (r *scratchRequest) observe(op string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrScratchRequestBudget), errors.Is(err, ErrScratchExhausted):
		r.noteRefusal(err)
		return err
	case isNoSpace(err):
		e := fmt.Errorf("%w: %w", ErrScratchExhausted, err)
		r.noteRefusal(e)
		return e
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrExist):
		return err
	case (op == "read" || op == "readat") && errors.Is(err, io.EOF):
		return err
	}
	r.latch(op, err)
	return err
}

// latch records the first latched error of the request and logs its errno once.
func (r *scratchRequest) latch(op string, err error) {
	r.rmu.Lock()
	if r.releasing || r.latched != nil {
		r.rmu.Unlock()
		return
	}
	r.latched = err
	r.rmu.Unlock()
	r.s.latchedReqs.Add(1)
	slog.Warn("pushbroker scratch I/O error; the request will fail as a transient scratch error",
		"op", op, "cause", causeString(err))
}

func (r *scratchRequest) trackFile(f *scratchFile) bool {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	if r.releasing {
		return false
	}
	if r.files == nil {
		r.files = make(map[*scratchFile]struct{})
	}
	r.files[f] = struct{}{}
	return true
}

func (r *scratchRequest) untrackFile(f *scratchFile) {
	r.rmu.Lock()
	delete(r.files, f)
	r.rmu.Unlock()
}

// trackRoot records a Chroot handle so release closes it. It reports false (and the caller
// must close the root) once release has begun.
func (r *scratchRequest) trackRoot(rt *os.Root) bool {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	if r.releasing {
		return false
	}
	r.roots = append(r.roots, rt)
	return true
}

// onRelease registers c to be closed first at release, before any file or root handle: it is
// the request's object storage. After release has begun it is closed at once.
func (r *scratchRequest) onRelease(c io.Closer) {
	r.rmu.Lock()
	if r.releasing {
		r.rmu.Unlock()
		_ = c.Close()
		return
	}
	r.closers = append(r.closers, c)
	r.rmu.Unlock()
}

// release ends the request: it stops observing and seals the charge, closes the storage,
// then every tracked file handle, Chroot root and the request root (a failed close never
// skips the next), and finally runs removeVerified. When removal cannot be verified the
// request becomes a retry entry that keeps its exact charge. It is idempotent.
func (r *scratchRequest) release() {
	r.once.Do(r.doRelease)
}

func (r *scratchRequest) doRelease() {
	s := r.s

	r.rmu.Lock()
	r.releasing = true
	closers := r.closers
	r.closers = nil
	r.rmu.Unlock()

	s.mu.Lock()
	r.sealed = true
	charge := r.charge
	s.mu.Unlock()

	// Step 1: the storage.
	for _, c := range closers {
		_ = c.Close()
	}

	// Step 2: everything still open.
	r.rmu.Lock()
	files := make([]*scratchFile, 0, len(r.files))
	for f := range r.files {
		files = append(files, f)
	}
	roots := r.roots
	r.files, r.roots = nil, nil
	r.rmu.Unlock()
	for _, f := range files {
		f.closeQuiet()
	}
	for _, rt := range roots {
		_ = rt.Close()
	}
	_ = r.root.Close()

	s.mu.Lock()
	hook := s.cleanupHook
	s.mu.Unlock()
	if hook != nil {
		hook()
	}

	// Step 3.
	e := &retryEntry{kind: kindRelease, req: r.name, id: r.id, hasID: true, charge: charge}
	_ = s.removeVerified(e, false)
}

// listNames returns the names directly under root.
func listNames(root *os.Root) ([]string, error) {
	d, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	return d.Readdirnames(-1)
}

// treeBlocks returns the bytes allocated (st_blocks*512) under dir, not dir itself. Every
// lookup is relative to a handle, symlinks are counted and never followed, and an entry that
// vanishes mid-walk is skipped. regularOnly counts regular files only.
func treeBlocks(dir *os.Root, regularOnly bool) (int64, error) {
	names, err := listNames(dir)
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, name := range names {
		fi, err := dir.Lstat(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return 0, err
		}
		if !regularOnly || fi.Mode().IsRegular() {
			sum += blocksOf(fi)
		}
		if !fi.IsDir() {
			continue
		}
		sub, err := dir.OpenRoot(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return 0, err
		}
		n, err := treeBlocks(sub, regularOnly)
		_ = sub.Close()
		if err != nil {
			return 0, err
		}
		sum += n
	}
	return sum, nil
}

// walkRequestTree is the real scratchOps.walkRequest.
func walkRequestTree(rr *os.Root, regularOnly bool) (int64, error) {
	var sum int64
	if !regularOnly {
		fi, err := rr.Lstat(".")
		if err != nil {
			return 0, err
		}
		sum = blocksOf(fi)
	}
	n, err := treeBlocks(rr, regularOnly)
	return sum + n, err
}

// walkPrivateTree is the real scratchOps.walkPrivate: the allocated bytes per top-level
// entry, the lock and the probe excluded.
func walkPrivateTree(root *os.Root) (map[string]int64, error) {
	names, err := listNames(root)
	if err != nil {
		return nil, err
	}
	m := make(map[string]int64, len(names))
	for _, name := range names {
		if name == scratchLockName || name == scratchProbeName {
			continue
		}
		fi, err := root.Lstat(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		b := blocksOf(fi)
		if fi.IsDir() {
			sub, err := root.OpenRoot(name)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, err
			}
			n, err := treeBlocks(sub, false)
			_ = sub.Close()
			if err != nil {
				return nil, err
			}
			b += n
		}
		m[name] = b
	}
	return m, nil
}

// emptyRoot is the real scratchOps.empty: it removes every child of a request directory.
func emptyRoot(rr *os.Root) error {
	names, err := listNames(rr)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		if err := rr.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
