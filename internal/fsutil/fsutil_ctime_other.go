//go:build !linux

package fsutil

import "os"

// FileCtimeNano returns 0 on platforms where Linux Stat_t.Ctim is unavailable.
func FileCtimeNano(_ os.FileInfo) int64 {
	return 0
}
