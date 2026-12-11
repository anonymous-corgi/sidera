//go:build unix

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

func getProcessMutex(path string) *sync.Mutex {
	v, _ := processLocks.LoadOrStore(path, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// AcquireFileLock acquires an exclusive in-process + OS flock on lockPath,
// blocking until available or ctx is cancelled.
func AcquireFileLock(ctx context.Context, lockPath string) (func() error, error) {
	clean := filepath.Clean(lockPath)
	if err := EnsureDir(filepath.Dir(clean), 0o755); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}

	mu := getProcessMutex(clean)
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
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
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
	unlock := func() error {
		var uerr error
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			uerr = f.Close()
			mu.Unlock()
		})
		return uerr
	}
	return unlock, nil
}

// TryAcquireFileLock attempts to acquire an exclusive in-process + OS flock on
// lockPath without blocking. Returns (unlock, true, nil) on success, or
// (nil, false, nil) if another goroutine or process currently holds the lock.
func TryAcquireFileLock(lockPath string) (func() error, bool, error) {
	clean := filepath.Clean(lockPath)
	if err := EnsureDir(filepath.Dir(clean), 0o755); err != nil {
		return nil, false, fmt.Errorf("create lock dir: %w", err)
	}
	mu := getProcessMutex(clean)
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
	unlock := func() error {
		var uerr error
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			uerr = f.Close()
			mu.Unlock()
		})
		return uerr
	}
	return unlock, true, nil
}
