//go:build unix

package fsutil

import (
	"errors"
	"os"
	"syscall"
)

func isPlatformModeRejected(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP)
}

func isPlatformSyncUnsupported(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP)
}

// FileInode returns the POSIX inode number of fi, or 0 if unavailable.
func FileInode(fi os.FileInfo) uint64 {
	if fi == nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino
	}
	return 0
}
