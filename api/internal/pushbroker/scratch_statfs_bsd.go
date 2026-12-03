//go:build darwin || freebsd

package pushbroker

import "golang.org/x/sys/unix"

// statfsBlockSize is the filesystem block size; these platforms have no separate fragment
// size field.
func statfsBlockSize(st *unix.Statfs_t) int64 {
	return int64(st.Bsize)
}
