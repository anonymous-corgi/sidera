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

// TryAcquireFileLock attempts a non-blocking exclusive in-process + OS flock on lockPath.
// Returns (unlock, true, nil) on success, or (nil, false, nil) if already held.
func TryAcquireFileLock(lockPath string) (func() error, bool, error) {
	clean := filepath.Clean(lockPath)
	if err := EnsureDir(filepath.Dir(clean), 0o755); err != nil {
		return nil, false, fmt.Errorf("create lock dir: %w", err)
	}
	v, _ := processLocks.LoadOrStore(clean, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	if !mu.TryLock() {
		return nil, false, nil
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, false, fmt.Errorf("open lock file %q: %w", clean, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		mu.Unlock()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("flock %q: %w", clean, err)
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
	}, true, nil
}

// AcquireFileLock acquires an exclusive in-process mutex + OS flock on lockPath.
func AcquireFileLock(ctx context.Context, lockPath string) (func() error, error) {
	for {
		unlock, ok, err := TryAcquireFileLock(lockPath)
		if err != nil || ok {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("acquire lock %q: %w", filepath.Clean(lockPath), ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
}

// IsFileLockHeld reports whether an exclusive lock is currently held on lockPath
// (either in-process or by another process) without blocking or contending with other readers.
func IsFileLockHeld(lockPath string) bool {
	clean := filepath.Clean(lockPath)
	f, err := os.Open(clean)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
