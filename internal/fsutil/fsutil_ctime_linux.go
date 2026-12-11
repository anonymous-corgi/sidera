//go:build linux

package fsutil

import (
	"os"
	"syscall"
)

// FileCtimeNano returns the POSIX ctime in nanoseconds, or 0 if unavailable.
func FileCtimeNano(fi os.FileInfo) int64 {
	if fi == nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ctim.Nano()
	}
	return 0
}
