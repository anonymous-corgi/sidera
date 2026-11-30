//go:build unix

package fsutil

import (
	"errors"
	"syscall"
)

func isPlatformModeRejected(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP)
}

func isPlatformSyncUnsupported(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EROFS)
}
