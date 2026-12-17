//go:build unix

package fsutil

import (
	"errors"
	"syscall"
)

func isPlatformUnsupported(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP)
}
