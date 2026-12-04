//go:build linux || darwin || freebsd

package pushbroker

// The platform half of the broker scratch: advisory locking, file identity, allocated
// blocks, owner and the filesystem block size. "unix" here means the three platforms that
// have flock(2), st_blocks and a statfs block-size field with the shapes used below
// (linux, darwin, freebsd); every other platform takes scratch_other.go, where nothing is
// reclaimed and everything found is charged.

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// scratchLockSupported reports that this platform can hold the exclusive scratch-root lock,
// so reclaim of crash leftovers is safe to run.
const scratchLockSupported = true

// oNoFollow is the O_NOFOLLOW flag the boot passes for the lock and the allocation probe.
// os.Root.OpenFile sets O_NOFOLLOW itself and then resolves a symlink at the final component
// inside the root, so an in-root symlink named .lock or .alloc-probe is followed, and one
// that points out of the root is refused. What keeps either name from being a symlink is
// the private root itself: a 0700 directory owned by the api uid (boot step 2 in
// newScratch), so only the api can create .lock or .alloc-probe there. The Invariant in
// scratch.go covers request entries only and is not what protects these two names.
const oNoFollow = syscall.O_NOFOLLOW

// lockExclusiveNB takes a non-blocking exclusive flock on f. Any error, EWOULDBLOCK,
// ENOLCK and EOPNOTSUPP included, is returned: the caller refuses to boot on all of them,
// because two processes must never share a scratch root.
func lockExclusiveNB(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// fileID is a filesystem object's identity, device and inode. It is what a retry entry
// stores, so a list of hundreds of thousands of entries stays small.
type fileID struct {
	dev, ino uint64
}

// fileIDOf returns fi's identity, or false when fi carries none.
func fileIDOf(fi os.FileInfo) (fileID, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}

// matches reports whether fi is the object id identifies (os.SameFile semantics).
func (id fileID) matches(fi os.FileInfo) bool {
	got, ok := fileIDOf(fi)
	return ok && got == id
}

// blocksOf returns the bytes fi occupies on disk (st_blocks * 512).
func blocksOf(fi os.FileInfo) int64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return roundUpAlloc(fi.Size())
	}
	return st.Blocks * 512
}

// ownedByProcess reports whether fi is owned by the process uid. A FileInfo with no owner
// information is reported as not owned, so the check fails closed.
func ownedByProcess(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// isNoSpace reports a real out-of-space or over-quota error.
func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// fsBlockSize returns the filesystem's allocation granularity for path, or 0 when it cannot
// be read.
func fsBlockSize(path string) int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0
	}
	return statfsBlockSize(&st)
}
