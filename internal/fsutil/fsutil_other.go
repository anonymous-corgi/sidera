//go:build !unix

package fsutil

func isPlatformModeRejected(_ error) bool {
	return false
}
