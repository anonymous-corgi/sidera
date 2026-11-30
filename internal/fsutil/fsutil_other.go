//go:build !unix

package fsutil

func isPlatformModeRejected(_ error) bool {
	return false
}

func isPlatformSyncUnsupported(_ error) bool {
	return false
}
