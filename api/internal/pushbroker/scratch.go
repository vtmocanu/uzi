package pushbroker

// Disk-backed, request-scoped broker scratch (issue #4910, D4).
//
// A Scratch owns one private root directory, <Dir>/uzi-pushbroker, opened as an *os.Root so
// the accesses that create, open, walk and remove entries are relative to the handle and
// cannot be redirected out of the root by a swapped directory or a symlink. Four accesses
// still go by path: two read-only ones, measureUnit's statfs and quiescent's listing, and two
// removals of the unconfigured default's own temporary base, the root's parent
// (CloseDefaultScratch after Close, and newAutoScratch when that default fails to boot). The
// private root itself is also created and checked by path at boot, before its handle exists.
// Each brokered publish begins a request (begin) that gets its own req-<32 hex> directory
// under that root, runs go-git on a billy adapter over the request's own *os.Root (rootfs.go)
// and releases the directory when it is done (scratch_request.go).
//
// The budget is a MARGIN, not a filesystem-proof bound: the broker reserves bytes before it
// writes and reconciles to the walked st_blocks after each phase, and allocation the
// reservations under-count between reconciliations (filesystem metadata, directory growth,
// speculative preallocation) is covered only by the margin the deployment leaves.
//
// No durability or atomicity is claimed. The scratch is disposable; custody, attempts,
// markers and refs live in Postgres and on the forge. What is claimed is recovery from a
// process crash or a container restart with the filesystem intact: boot reclaims what a
// crash left behind and rebuilds the counter from disk.
//
// The invariant every identity check below leans on: only the broker creates, renames or
// removes request entries inside the 0700 private root of the api uid.

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	scratchDirName   = "uzi-pushbroker"
	scratchLockName  = ".lock"
	scratchProbeName = ".alloc-probe"
	scratchReqPrefix = "req-"

	// scratchChunk is the largest write reserved and issued as one unit.
	scratchChunk = 1 << 20

	// scratchMinUnit floors the measured allocation unit: inline-data filesystems can report
	// zero blocks for a one-byte file.
	scratchMinUnit = 4096

	defaultScratchRetryInterval = 60 * time.Second
	defaultScratchTotalBytes    = 2 << 30
	defaultScratchRequestBytes  = 1 << 30
)

var (
	// ErrScratchExhausted means the process-wide scratch budget is spent, the disk reported
	// ENOSPC or EDQUOT, or admission is degraded. It is a pre-send refusal: the caller maps
	// it to busy.
	ErrScratchExhausted = errors.New("pushbroker: scratch space exhausted")

	// ErrScratchDegraded is ErrScratchExhausted answered while the boot-time charge scan has
	// not yet succeeded, so every publish is refused. errors.Is matches both sentinels; the
	// caller adds the scratch_degraded=true log attribute and answers busy as for any other
	// exhaustion.
	ErrScratchDegraded = fmt.Errorf("%w: accounting is degraded", ErrScratchExhausted)

	// ErrScratchRequestBudget means one request tried to hold more scratch than its
	// per-request budget. It is deterministic for that input and maps to busy.
	ErrScratchRequestBudget = errors.New("pushbroker: request scratch budget exceeded")

	// ErrScratchIO means the scratch disk reported an I/O error (a latched OS error, a failed
	// reconciliation walk, or a request directory that could not be set up). It is transient
	// and pre-send.
	ErrScratchIO = errors.New("pushbroker: scratch I/O error")
)

// ScratchConfig configures a Scratch.
type ScratchConfig struct {
	// Dir is the base directory; the private root is <Dir>/uzi-pushbroker.
	Dir string
	// TotalBytes is the process-wide budget.
	TotalBytes int64
	// RequestBytes is the per-request budget. It must not exceed TotalBytes.
	RequestBytes int64
	// RetryInterval is the background loop's tick. Zero means 60 seconds.
	RetryInterval time.Duration

	// seam installs test seams before boot (nil members keep the real operation). Unexported:
	// only this package's tests can set it.
	seam *scratchOps
}

// scratchOps is the per-Scratch seam over the private root's operations, so tests can
// inject faults without touching process-wide state. Every nil member means the real
// operation.
type scratchOps struct {
	mkdir     func(root *os.Root, name string, perm os.FileMode) error
	openRoot  func(root *os.Root, name string) (*os.Root, error)
	lstat     func(root *os.Root, name string) (os.FileInfo, error)
	remove    func(root *os.Root, name string) error
	removeAll func(root *os.Root, name string) error
	// empty removes every child of a request directory opened as rr (release's emptying step).
	empty func(rr *os.Root) error
	// list returns the names directly under the private root (reclaim's listing).
	list func(root *os.Root) ([]string, error)
	// walkPrivate returns the allocated bytes per top-level entry under the private root,
	// excluding the lock and the probe (boot's charge scan and the degraded rescan).
	walkPrivate func(root *os.Root) (map[string]int64, error)
	// walkRequest returns the allocated bytes under a request root (reconcile).
	walkRequest func(rr *os.Root, regularOnly bool) (int64, error)
	// barrier runs inside removeVerified after the final Lstat reported removal and before
	// the accounting critical section.
	barrier func()
	// afterPrivLstat runs at boot between the private root's Lstat and its OpenRoot.
	afterPrivLstat func()
}

// realScratchOps returns the real operations.
func realScratchOps() *scratchOps {
	return &scratchOps{
		mkdir:     func(r *os.Root, name string, perm os.FileMode) error { return r.Mkdir(name, perm) },
		openRoot:  func(r *os.Root, name string) (*os.Root, error) { return r.OpenRoot(name) },
		lstat:     func(r *os.Root, name string) (os.FileInfo, error) { return r.Lstat(name) },
		remove:    func(r *os.Root, name string) error { return r.Remove(name) },
		removeAll: func(r *os.Root, name string) error { return r.RemoveAll(name) },
		empty:     emptyRoot,
		list:      listNames,
		walkPrivate: func(r *os.Root) (map[string]int64, error) {
			return walkPrivateTree(r)
		},
		walkRequest: walkRequestTree,
	}
}

// withDefaults returns a copy of o with every nil member filled from the real operations.
func (o scratchOps) withDefaults() *scratchOps {
	d := realScratchOps()
	if o.mkdir != nil {
		d.mkdir = o.mkdir
	}
	if o.openRoot != nil {
		d.openRoot = o.openRoot
	}
	if o.lstat != nil {
		d.lstat = o.lstat
	}
	if o.remove != nil {
		d.remove = o.remove
	}
	if o.removeAll != nil {
		d.removeAll = o.removeAll
	}
	if o.empty != nil {
		d.empty = o.empty
	}
	if o.list != nil {
		d.list = o.list
	}
	if o.walkPrivate != nil {
		d.walkPrivate = o.walkPrivate
	}
	if o.walkRequest != nil {
		d.walkRequest = o.walkRequest
	}
	d.barrier = o.barrier
	d.afterPrivLstat = o.afterPrivLstat
	return d
}

type cleanupKind int

const (
	// kindBegin is a request directory whose begin() could not set it up or remove it again;
	// it was never written to.
	kindBegin cleanupKind = iota
	// kindRelease is a request directory that was used and whose release could not verify
	// removal (or a crash leftover reclaim could not remove).
	kindRelease
)

func (k cleanupKind) String() string {
	if k == kindBegin {
		return "begin"
	}
	return "release"
}

// retryEntry is one cleanup the loop must still verify: a request directory whose removal
// has not been confirmed, and the exact charge it holds. Its mutable fields are guarded by
// Scratch.mu once the entry is listed.
type retryEntry struct {
	kind   cleanupKind
	req    string
	id     fileID
	hasID  bool
	charge int64

	errLogged bool
}

// Scratch is the broker's disk scratch: one private root, one process-wide budget and the
// retry list of cleanups that could not be verified. Use NewScratch or ConfigureScratch.
type Scratch struct {
	privPath string
	interval time.Duration
	// totalBudget, reqBudget and unit are fixed once boot returns.
	totalBudget int64
	reqBudget   int64
	unit        int64

	opsPtr   atomic.Pointer[scratchOps]
	faultPtr atomic.Pointer[faultFn]

	// mu is the accounting mutex: it is the one place the process counter, every request's
	// charge, the degraded flag and the retry list change.
	mu       sync.Mutex
	used     int64
	degraded bool
	closed   bool
	// retry lists the cleanups still to verify, keyed by request directory name (a 128-bit
	// random name, so unique) so that dequeueing is O(1) when hundreds of thousands drain.
	retry       map[string]*retryEntry
	cleanupHook func()

	// latchedReqs counts requests whose I/O-error latch fired; CheckDefaultScratchQuiescent
	// reads it.
	latchedReqs atomic.Int64

	root *os.Root
	lock *os.File

	closeOnce sync.Once
	closeErr  error
	stop      chan struct{}
	loopDone  chan struct{}

	// autoDir is the per-process temporary base of an unconfigured default scratch.
	autoDir string
	// initErr is set on the stand-in returned when an unconfigured default could not be
	// created; every begin then refuses.
	initErr error
}

// faultFn is the rootFS fault hook: it is consulted before each rootFS OS call with the
// operation and the request-root-relative name, and a non-nil result stands in for the
// call's error.
type faultFn func(op, name string) error

var scratchReqPattern = regexp.MustCompile(`^req-[0-9a-f]{32}$`)

// NewScratch boots a scratch under cfg.Dir: it secures the private root, takes the
// exclusive lock, reclaims what a crash left behind, measures the allocation unit, charges
// what remains and starts the background loop. An error means the process must refuse to
// boot.
func NewScratch(cfg ScratchConfig) (*Scratch, error) {
	return newScratch(cfg, true)
}

// newScratch is NewScratch; runLoop false starts no background loop (the unconfigured
// default).
func newScratch(cfg ScratchConfig, runLoop bool) (*Scratch, error) {
	if cfg.TotalBytes <= 0 || cfg.RequestBytes <= 0 {
		return nil, errors.New("pushbroker: scratch budgets must be positive")
	}
	if cfg.RequestBytes > cfg.TotalBytes {
		return nil, fmt.Errorf("pushbroker: scratch request budget %d exceeds the total %d", cfg.RequestBytes, cfg.TotalBytes)
	}
	base, err := cleanScratchBase(cfg.Dir)
	if err != nil {
		return nil, err
	}
	interval := cfg.RetryInterval
	if interval <= 0 {
		interval = defaultScratchRetryInterval
	}
	ops := realScratchOps()
	if cfg.seam != nil {
		ops = cfg.seam.withDefaults()
	}

	// Step 2: the private root, a real 0700 directory owned by this uid.
	priv := filepath.Join(base, scratchDirName)
	if err := os.Mkdir(priv, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("pushbroker: create scratch root: %w", err)
	}
	lfi, err := os.Lstat(priv)
	if err != nil {
		return nil, fmt.Errorf("pushbroker: stat scratch root: %w", err)
	}
	if !lfi.Mode().IsDir() || lfi.Mode()&fs.ModeSymlink != 0 {
		return nil, errors.New("pushbroker: scratch root is not a real directory")
	}
	if !ownedByProcess(lfi) {
		return nil, errors.New("pushbroker: scratch root is not owned by the process user")
	}
	if lfi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("pushbroker: scratch root is accessible to other users")
	}
	if ops.afterPrivLstat != nil {
		ops.afterPrivLstat()
	}

	// Step 3: from here on the entries under the private root are reached through the handle.
	root, err := os.OpenRoot(priv)
	if err != nil {
		return nil, fmt.Errorf("pushbroker: open scratch root: %w", err)
	}
	rfi, err := root.Stat(".")
	if err != nil || !os.SameFile(lfi, rfi) {
		_ = root.Close()
		return nil, errors.New("pushbroker: scratch root changed while it was being opened")
	}

	// Step 4: two processes must never share a scratch root.
	lk, err := root.OpenFile(scratchLockName, os.O_RDWR|os.O_CREATE|oNoFollow, 0o600)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("pushbroker: open scratch lock: %w", err)
	}
	if err := lockExclusiveNB(lk); err != nil {
		_ = lk.Close()
		_ = root.Close()
		return nil, fmt.Errorf("pushbroker: scratch root is in use or cannot be locked: %w", err)
	}

	s := &Scratch{
		privPath:    priv,
		interval:    interval,
		totalBudget: cfg.TotalBytes,
		reqBudget:   cfg.RequestBytes,
		root:        root,
		lock:        lk,
	}
	s.opsPtr.Store(ops)

	// Step 5: reclaim what a crash left behind. Only with the lock proven can a leftover be
	// told apart from another process's live request.
	var leftovers []*retryEntry
	reclaimed := 0
	listFailed := false
	if scratchLockSupported {
		reclaimed, leftovers, listFailed = s.reclaim(ops)
	}

	// Step 6: the allocation unit.
	s.unit = s.measureUnit()

	// Step 7: charge what is left. A reclaim that could not list the root left leftovers that
	// nothing listed, so it degrades the boot exactly as a failed scan does: the whole total is
	// charged and the rescan queues what it finds.
	if m, werr := ops.walkPrivate(root); werr != nil || listFailed {
		s.degraded = true
		s.used = s.totalBudget
		slog.Error("pushbroker scratch boot scan failed; booting degraded and refusing every publish as busy",
			"reclaim_listing_failed", listFailed, "charge_scan_failed", werr != nil, "leftover_entries", len(leftovers))
	} else {
		for _, b := range m {
			s.used += b
		}
		for _, e := range leftovers {
			e.charge = m[e.req]
		}
	}
	for _, e := range leftovers {
		s.enqueueLocked(e)
	}

	slog.Info("pushbroker scratch ready",
		"reclaimed", reclaimed, "leftover_entries", len(leftovers), "charged_bytes", s.used,
		"unit_bytes", s.unit, "total_bytes", s.totalBudget, "request_bytes", s.reqBudget)

	// Step 8: the loop runs on every boot, degraded or not.
	if runLoop {
		s.stop = make(chan struct{})
		s.loopDone = make(chan struct{})
		go s.loop()
	}
	return s, nil
}

// cleanScratchBase makes base absolute and clean and refuses any ".." element.
func cleanScratchBase(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("pushbroker: scratch directory is empty")
	}
	if slices.Contains(strings.Split(filepath.ToSlash(dir), "/"), "..") {
		return "", errors.New("pushbroker: scratch directory must not contain '..'")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("pushbroker: resolve scratch directory: %w", err)
	}
	return abs, nil
}

// reclaim removes every real req-<32 hex> directory under the private root and counts them.
// A directory it cannot remove, and a name whose first Lstat failed (so it cannot be told from
// a real directory and is never removed here), join the returned leftovers as release entries:
// the first with the identity its Lstat gave, the second with none, which removeVerified
// adopts later when the name is a real directory and never removes otherwise. Their charge is
// filled in by step 7's scan or the degraded rescan. A name that is not a directory is left
// alone and stays charged by the scan. listFailed means the private root could not be listed:
// nothing was reclaimed or listed, and the caller boots degraded so the rescan can queue what
// is on disk. It never refuses boot.
func (s *Scratch) reclaim(ops *scratchOps) (reclaimed int, leftovers []*retryEntry, listFailed bool) {
	names, err := ops.list(s.root)
	if err != nil {
		return 0, nil, true
	}
	for _, name := range names {
		if !scratchReqPattern.MatchString(name) {
			continue
		}
		fi, err := ops.lstat(s.root, name)
		if err != nil {
			leftovers = append(leftovers, leftoverEntry(name, nil))
			continue
		}
		if !fi.Mode().IsDir() {
			continue
		}
		if err := ops.removeAll(s.root, name); err == nil {
			if _, lerr := ops.lstat(s.root, name); errors.Is(lerr, fs.ErrNotExist) {
				reclaimed++
				continue
			}
		}
		leftovers = append(leftovers, leftoverEntry(name, fi))
	}
	if len(leftovers) > 0 {
		slog.Error("pushbroker scratch could not reclaim every crash leftover; they stay charged until removal is verified",
			"leftover_entries", len(leftovers))
	}
	return reclaimed, leftovers, false
}

// leftoverEntry is the release entry for a crash leftover. fi is its Lstat, or nil when the
// Lstat failed and the entry carries no identity.
func leftoverEntry(name string, fi os.FileInfo) *retryEntry {
	e := &retryEntry{kind: kindRelease, req: name}
	if fi != nil {
		e.id, e.hasID = fileIDOf(fi)
	}
	return e
}

// measureUnit measures the allocation unit with a one-byte probe file and returns
// max(measured, statfs block size, 4096). A failed probe yields 4096 and a WARN.
func (s *Scratch) measureUnit() int64 {
	f, err := s.root.OpenFile(scratchProbeName, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|oNoFollow, 0o600)
	if err != nil {
		slog.Warn("pushbroker scratch allocation probe failed; assuming a 4096-byte unit")
		return scratchMinUnit
	}
	_, werr := f.Write([]byte{0})
	fi, serr := f.Stat()
	cerr := f.Close()
	rerr := s.root.Remove(scratchProbeName)
	if werr != nil || serr != nil || cerr != nil {
		slog.Warn("pushbroker scratch allocation probe failed; assuming a 4096-byte unit")
		return scratchMinUnit
	}
	if rerr != nil {
		slog.Warn("pushbroker scratch could not remove its allocation probe; it is excluded from the charge")
	}
	return max(blocksOf(fi), fsBlockSize(s.privPath), scratchMinUnit)
}

// loop is the always-on background loop: at most one tick per interval until Close.
func (s *Scratch) loop() {
	defer close(s.loopDone)
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.tick()
		}
	}
}

// tick is one loop iteration: while degraded it rescans, and it always drains the retry
// list.
func (s *Scratch) tick() {
	if s.Degraded() {
		s.rescan()
	}
	s.retryOnce()
}

// rescan retries the boot charge scan. On success the counter becomes what was found,
// replacing the full-total charge, every real request directory the retry list does not hold
// yet joins it (an entry that is already listed is kept, never replaced), each listed entry's
// charge becomes what the scan attributed to its name, and the degraded flag clears, all under
// the accounting mutex. No begin() runs while degraded, so nothing is double-charged.
func (s *Scratch) rescan() {
	ops := s.ops()
	m, err := ops.walkPrivate(s.root)
	if err != nil {
		return
	}
	var sum int64
	for _, b := range m {
		sum += b
	}
	found := leftoverDirs(ops, s.root, m)
	s.mu.Lock()
	if !s.degraded {
		s.mu.Unlock()
		return
	}
	s.used = sum
	for _, e := range found {
		if _, ok := s.retry[e.req]; !ok {
			s.enqueueLocked(e)
		}
	}
	for _, e := range s.retry {
		e.charge = m[e.req]
	}
	s.degraded = false
	n := len(s.retry)
	s.mu.Unlock()
	slog.Info("pushbroker scratch charge scan recovered; admission resumes", "charged_bytes", sum, "retry_entries", n)
}

// leftoverDirs returns a release entry for every real req-<32 hex> directory named in a charge
// scan. Only the degraded rescan calls it: begin refuses while degraded and the lock keeps
// another process out of the root, so such a directory is a crash leftover that boot's
// listing never reached, not a live request. A name whose Lstat fails gets an entry with no
// identity, as in reclaim; a name that is not a directory gets none. Without the lock nothing
// is reclaimed, here included.
func leftoverDirs(ops *scratchOps, root *os.Root, m map[string]int64) []*retryEntry {
	if !scratchLockSupported {
		return nil
	}
	var found []*retryEntry
	for name := range m {
		if !scratchReqPattern.MatchString(name) {
			continue
		}
		fi, err := ops.lstat(root, name)
		switch {
		case err != nil:
			found = append(found, leftoverEntry(name, nil))
		case fi.Mode().IsDir():
			found = append(found, leftoverEntry(name, fi))
		}
	}
	return found
}

// retryOnce runs every listed cleanup through removeVerified once.
func (s *Scratch) retryOnce() {
	s.mu.Lock()
	entries := make([]*retryEntry, 0, len(s.retry))
	for _, e := range s.retry {
		entries = append(entries, e)
	}
	s.mu.Unlock()
	for _, e := range entries {
		_ = s.removeVerified(e, true)
	}
}

// enqueueLocked lists e. The caller holds s.mu.
func (s *Scratch) enqueueLocked(e *retryEntry) {
	if s.retry == nil {
		s.retry = make(map[string]*retryEntry)
	}
	s.retry[e.req] = e
}

var (
	errCleanupNotRemovable = errors.New("scratch entry is not the directory this request created")
	errCleanupStillPresent = errors.New("scratch entry still present after removal")
)

// removeVerified is the one helper begin(), release and every loop tick use, and the only
// place a charge is subtracted. listed says whether e is already on the retry list.
//
//  1. Lstat the name. Not-exist counts as verified removal. With no recorded identity a real
//     directory is adopted as the identity. That is safe for the two kinds of entry that carry
//     none: this request's own 128-bit random name, and a boot leftover queued without one
//     because its Lstat failed (in reclaim or in the degraded rescan). The exclusive flock
//     keeps another process out, the private root is a 0700 directory owned by the api uid,
//     and nothing but the broker creates req-* names there. Anything else (a file, a symlink,
//     an identity mismatch, an Lstat error) is never removed: the entry stays listed and
//     charged and an ERROR is logged once.
//  2. Kind release only: empty the directory through a fresh OpenRoot that passes the
//     identity check.
//  3. Remove the name (non-recursive: it only ever removes an empty directory).
//  4. Lstat must report not-exist. Only then, under the accounting mutex, the entry is
//     dequeued and exactly its charge subtracted in one critical section, so a concurrent
//     tick subtracts nothing. The syscalls run outside the mutex.
//
// On failure an unlisted entry joins the retry list with its charge kept.
func (s *Scratch) removeVerified(e *retryEntry, listed bool) error {
	if err := s.removeSteps(e); err != nil {
		s.noteCleanupFailure(e, listed, err)
		return err
	}
	if h := s.ops().barrier; h != nil {
		h()
	}
	s.mu.Lock()
	if listed {
		if cur, ok := s.retry[e.req]; ok && cur == e {
			delete(s.retry, e.req)
			s.used -= e.charge
		}
	} else {
		s.used -= e.charge
	}
	s.mu.Unlock()
	return nil
}

// removeSteps runs steps 1 to 4 outside the accounting mutex and returns nil only once the
// name is verified gone.
func (s *Scratch) removeSteps(e *retryEntry) error {
	ops := s.ops()
	s.mu.Lock()
	id, hasID := e.id, e.hasID
	s.mu.Unlock()

	fi, err := ops.lstat(s.root, e.req)
	switch {
	case err == nil:
		if !fi.Mode().IsDir() {
			return errCleanupNotRemovable
		}
		if !hasID {
			id, hasID = fileIDOf(fi)
			if !hasID {
				return errCleanupNotRemovable
			}
			s.mu.Lock()
			e.id, e.hasID = id, true
			s.mu.Unlock()
		} else if !id.matches(fi) {
			return errCleanupNotRemovable
		}
		if e.kind == kindRelease {
			if err := s.emptyVerified(ops, e.req, id); err != nil {
				return err
			}
		}
		rmErr := ops.remove(s.root, e.req)
		_, lerr := ops.lstat(s.root, e.req)
		switch {
		case lerr == nil:
			return errors.Join(errCleanupStillPresent, rmErr)
		case !errors.Is(lerr, fs.ErrNotExist):
			return errors.Join(lerr, rmErr)
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
}

// emptyVerified empties the request directory through a fresh root handle that must be the
// directory the entry recorded.
func (s *Scratch) emptyVerified(ops *scratchOps, req string, id fileID) error {
	rr, err := ops.openRoot(s.root, req)
	if err != nil {
		return err
	}
	defer func() { _ = rr.Close() }()
	ri, err := rr.Stat(".")
	if err != nil {
		return err
	}
	if !id.matches(ri) {
		return errCleanupNotRemovable
	}
	return ops.empty(rr)
}

// noteCleanupFailure keeps a failed cleanup's charge: an unlisted entry joins the retry
// list, and the first failure of an entry logs an ERROR.
func (s *Scratch) noteCleanupFailure(e *retryEntry, listed bool, cause error) {
	s.mu.Lock()
	if !listed {
		s.enqueueLocked(e)
	}
	first := !e.errLogged
	e.errLogged = true
	n := len(s.retry)
	s.mu.Unlock()
	if first {
		slog.Error("pushbroker scratch cleanup could not be verified; the charge stays until a retry confirms removal",
			"kind", e.kind.String(), "retry_entries", n, "cause", causeString(cause))
	}
}

// causeString names an error by its errno when it has one and by a fixed label otherwise,
// so logs never carry names from the scratch.
func causeString(err error) string {
	switch {
	case errors.Is(err, errCleanupNotRemovable):
		return "not the directory this request created"
	case errors.Is(err, errCleanupStillPresent):
		return "still present after removal"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	return "other"
}

// ops returns the current private-root operations.
func (s *Scratch) ops() *scratchOps { return s.opsPtr.Load() }

// mutateOps replaces the seam with a modified copy. Tests only.
func (s *Scratch) mutateOps(fn func(o *scratchOps)) {
	cur := *s.ops()
	fn(&cur)
	s.opsPtr.Store(&cur)
}

// setFaultHook installs the rootFS fault hook (nil clears it). Tests only.
func (s *Scratch) setFaultHook(fn func(op, name string) error) {
	if fn == nil {
		s.faultPtr.Store(nil)
		return
	}
	f := faultFn(fn)
	s.faultPtr.Store(&f)
}

// fault consults the rootFS fault hook.
func (s *Scratch) fault(op, name string) error {
	if p := s.faultPtr.Load(); p != nil {
		return (*p)(op, name)
	}
	return nil
}

// Used reports the currently charged bytes: the sum of every request's charge, every retry
// entry's charge and what boot found on disk. While degraded it is the whole total.
func (s *Scratch) Used() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Degraded reports whether the boot-time charge scan has failed and not yet recovered.
// While degraded every begin is refused with ErrScratchDegraded.
func (s *Scratch) Degraded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.degraded
}

// retryLen is the number of listed cleanups.
func (s *Scratch) retryLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.retry)
}

// SetCleanupHook installs fn to be called inside every request's release, after its handles
// are closed and before removeVerified runs; nil removes it. It is a TEST SEAM exported
// only because the handler tests of the publish slot (D3 item 4) live in another package:
// production never sets it, and a nil hook is inert. fn runs outside every Scratch lock, so
// it may block (that is its use) without stopping other requests, and it may read Used.
func (s *Scratch) SetCleanupHook(fn func()) {
	s.mu.Lock()
	s.cleanupHook = fn
	s.mu.Unlock()
}

// Close stops the background loop and closes the private root and the lock. It is safe to
// call more than once. Requests still in flight keep their own handles; a cleanup that
// cannot run afterwards is left for the next boot's reclaim.
func (s *Scratch) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		if s.stop != nil {
			close(s.stop)
			<-s.loopDone
		}
		var errs []error
		if s.root != nil {
			errs = append(errs, s.root.Close())
		}
		if s.lock != nil {
			errs = append(errs, s.lock.Close())
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// quiescent checks that the scratch holds nothing: no charge, no retry entry, no req-*
// entry on disk and no request that latched an I/O error.
func (s *Scratch) quiescent() error {
	var problems []error
	s.mu.Lock()
	used, listed, degraded := s.used, len(s.retry), s.degraded
	s.mu.Unlock()
	if used != 0 {
		problems = append(problems, fmt.Errorf("scratch still charges %d bytes", used))
	}
	if listed != 0 {
		problems = append(problems, fmt.Errorf("scratch retry list holds %d entries", listed))
	}
	if degraded {
		problems = append(problems, errors.New("scratch is degraded"))
	}
	if n := s.latchedReqs.Load(); n != 0 {
		problems = append(problems, fmt.Errorf("%d request(s) latched an I/O error", n))
	}
	if entries, err := os.ReadDir(s.privPath); err != nil {
		problems = append(problems, fmt.Errorf("list scratch root: %w", err))
	} else {
		left := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), scratchReqPrefix) {
				left++
			}
		}
		if left != 0 {
			problems = append(problems, fmt.Errorf("%d req-* entries remain on disk", left))
		}
	}
	return errors.Join(problems...)
}

var (
	defaultMu      sync.Mutex
	defaultScratch *Scratch
)

// ConfigureScratch boots a Scratch with NewScratch and installs it as the process default.
// main calls it once, before the workersvc is built. It fails when a default already exists
// (a configured one, or the per-process temporary one an earlier unconfigured publish
// created).
func ConfigureScratch(cfg ScratchConfig) (*Scratch, error) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultScratch != nil {
		return nil, errors.New("pushbroker: scratch is already configured")
	}
	s, err := NewScratch(cfg)
	if err != nil {
		return nil, err
	}
	defaultScratch = s
	return s, nil
}

// scratchFor returns o, or the process default. An unconfigured process (tests) gets a
// per-process os.MkdirTemp root with no reclaim and no background loop, and a one-time
// WARN. When even that cannot be created the returned Scratch refuses every begin.
func scratchFor(o *Scratch) *Scratch {
	if o != nil {
		return o
	}
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultScratch == nil {
		defaultScratch = newAutoScratch()
	}
	return defaultScratch
}

func newAutoScratch() *Scratch {
	slog.Warn("pushbroker scratch is not configured; using a per-process temporary directory")
	dir, err := os.MkdirTemp("", "uzi-pushbroker-default-")
	if err != nil {
		return &Scratch{initErr: err}
	}
	s, err := newScratch(ScratchConfig{Dir: dir, TotalBytes: defaultScratchTotalBytes, RequestBytes: defaultScratchRequestBytes}, false)
	if err != nil {
		_ = os.RemoveAll(dir)
		return &Scratch{initErr: err}
	}
	s.autoDir = dir
	return s
}

// CheckDefaultScratchQuiescent is for a test binary's TestMain: it reports an error unless
// the process default scratch (if one was ever created) holds nothing, that is no charge,
// no retry entry, no req-* entry on disk, and no request ever latched an I/O error. It
// returns nil when no default was ever created.
func CheckDefaultScratchQuiescent() error {
	defaultMu.Lock()
	s := defaultScratch
	defaultMu.Unlock()
	if s == nil || s.root == nil {
		return nil
	}
	return s.quiescent()
}

// CloseDefaultScratch closes the process default scratch (if any) and, for the
// per-process temporary one, removes its directory. A test binary's TestMain calls it
// after CheckDefaultScratchQuiescent so a run leaves nothing behind.
func CloseDefaultScratch() error {
	defaultMu.Lock()
	s := defaultScratch
	defaultScratch = nil
	defaultMu.Unlock()
	if s == nil {
		return nil
	}
	err := s.Close()
	if s.autoDir != "" {
		err = errors.Join(err, os.RemoveAll(s.autoDir))
	}
	return err
}

// roundUpAlloc rounds size up to the minimum allocation unit.
func roundUpAlloc(size int64) int64 {
	if size <= 0 {
		return 0
	}
	return (size + scratchMinUnit - 1) / scratchMinUnit * scratchMinUnit
}
