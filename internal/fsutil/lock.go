package fsutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var processLocks sync.Map // cleanPath -> *sync.Mutex

// AcquireFileLock acquires an exclusive in-process mutex + OS flock on lockPath.
func AcquireFileLock(ctx context.Context, lockPath string) (func() error, error) {
	clean := filepath.Clean(lockPath)
	if err := EnsureDir(filepath.Dir(clean), 0o755); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	v, _ := processLocks.LoadOrStore(clean, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("acquire lock %q: %w", clean, ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("open lock file %q: %w", clean, err)
	}
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			break
		} else if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			mu.Unlock()
			return nil, fmt.Errorf("flock %q: %w", clean, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			mu.Unlock()
			return nil, fmt.Errorf("acquire flock %q: %w", clean, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	var once sync.Once
	return func() error {
		var uerr error
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			uerr = f.Close()
			mu.Unlock()
		})
		return uerr
	}, nil
}
