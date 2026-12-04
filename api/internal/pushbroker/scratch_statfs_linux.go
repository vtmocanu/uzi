//go:build linux

package pushbroker

import "golang.org/x/sys/unix"

// statfsBlockSize is the fragment size, the filesystem's allocation granularity.
func statfsBlockSize(st *unix.Statfs_t) int64 {
	return int64(st.Frsize)
}
