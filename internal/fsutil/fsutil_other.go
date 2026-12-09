//go:build !unix

package fsutil

import "os"

func isPlatformModeRejected(_ error) bool {
	return false
}

func isPlatformSyncUnsupported(_ error) bool {
	return false
}

// FileInode returns 0 on non-Unix platforms.
func FileInode(_ os.FileInfo) uint64 {
	return 0
}
