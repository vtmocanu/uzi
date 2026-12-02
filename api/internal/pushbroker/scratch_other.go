//go:build !(linux || darwin || freebsd)

package pushbroker

// The portable fallback of the broker scratch platform layer (see scratch_unix.go). With no
// way to hold the exclusive root lock, nothing is reclaimed at boot and every entry found
// under the private root is charged.

import "os"

// scratchLockSupported is false: without the lock, a leftover request directory cannot be
// told apart from another process's live one, so reclaim does not run.
const scratchLockSupported = false

// oNoFollow is unavailable on this platform; the root handle still confines every path.
const oNoFollow = 0

// lockExclusiveNB is a no-op here.
func lockExclusiveNB(*os.File) error { return nil }

// fileID is a filesystem object's identity. Without device and inode numbers it keeps the
// FileInfo and compares with os.SameFile.
type fileID struct {
	fi os.FileInfo
}

// fileIDOf returns fi's identity.
func fileIDOf(fi os.FileInfo) (fileID, bool) {
	return fileID{fi: fi}, fi != nil
}

// matches reports whether fi is the object id identifies.
func (id fileID) matches(fi os.FileInfo) bool {
	return id.fi != nil && os.SameFile(id.fi, fi)
}

// blocksOf approximates the bytes fi occupies on disk.
func blocksOf(fi os.FileInfo) int64 {
	return roundUpAlloc(fi.Size())
}

// ownedByProcess cannot be established here, so it is reported as true; the private root
// is created by this process in the first place.
func ownedByProcess(os.FileInfo) bool { return true }

// isNoSpace reports nothing here; the platform's out-of-space errors are latched instead.
func isNoSpace(error) bool { return false }

// fsBlockSize is unknown here.
func fsBlockSize(string) int64 { return 0 }
