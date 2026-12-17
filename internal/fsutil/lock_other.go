//go:build !unix

package fsutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const staleLockAge = 10 * time.Minute

// AcquireFileLock acquires an exclusive in-process mutex + lockfile on non-Unix platforms.
func AcquireFileLock(ctx context.Context, lockPath string) (func() error, error) {
	clean := filepath.Clean(lockPath)
	mu, err := acquireProcessMutex(ctx, clean)
	if err != nil {
		return nil, err
	}
	for {
		f, err := os.OpenFile(clean, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			_ = f.Close()
			break
		}
		if !errors.Is(err, os.ErrExist) {
			mu.Unlock()
			return nil, fmt.Errorf("create lock file %q: %w", clean, err)
		}
		if info, serr := os.Stat(clean); serr == nil && time.Since(info.ModTime()) > staleLockAge {
			_ = os.Remove(clean)
			continue
		}
		select {
		case <-ctx.Done():
			mu.Unlock()
			return nil, fmt.Errorf("acquire lock %q: %w", clean, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	var once sync.Once
	return func() error {
		var uerr error
		once.Do(func() {
			uerr = os.Remove(clean)
			mu.Unlock()
		})
		return uerr
	}, nil
}
