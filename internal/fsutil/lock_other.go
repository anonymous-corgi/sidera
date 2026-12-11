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

var processLocks sync.Map // cleanPath -> *sync.Mutex

func getProcessMutex(path string) *sync.Mutex {
	v, _ := processLocks.LoadOrStore(path, &sync.Mutex{})
	return v.(*sync.Mutex)
}

const staleLockAge = 10 * time.Minute

// AcquireFileLock acquires an exclusive in-process mutex + exclusive lockfile
// on non-Unix platforms, blocking until available or ctx is cancelled.
// Lockfiles older than staleLockAge are treated as crashed leftovers and cleaned up (#64).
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

	var f *os.File
	for {
		var err error
		f, err = os.OpenFile(clean, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "pid=%d\ncreated=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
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
	_ = f.Close()

	var once sync.Once
	unlock := func() error {
		var uerr error
		once.Do(func() {
			uerr = os.Remove(clean)
			mu.Unlock()
		})
		return uerr
	}
	return unlock, nil
}

// TryAcquireFileLock attempts to acquire an exclusive in-process + lockfile
// lock without blocking.
func TryAcquireFileLock(lockPath string) (func() error, bool, error) {
	clean := filepath.Clean(lockPath)
	if err := EnsureDir(filepath.Dir(clean), 0o755); err != nil {
		return nil, false, fmt.Errorf("create lock dir: %w", err)
	}
	mu := getProcessMutex(clean)
	if !mu.TryLock() {
		return nil, false, nil
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if info, serr := os.Stat(clean); serr == nil && time.Since(info.ModTime()) > staleLockAge {
				_ = os.Remove(clean)
				f, err = os.OpenFile(clean, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
			}
		}
		if err != nil {
			mu.Unlock()
			if errors.Is(err, os.ErrExist) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("create lock file %q: %w", clean, err)
		}
	}
	_, _ = fmt.Fprintf(f, "pid=%d\ncreated=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
	_ = f.Close()
	var once sync.Once
	unlock := func() error {
		var uerr error
		once.Do(func() {
			uerr = os.Remove(clean)
			mu.Unlock()
		})
		return uerr
	}
	return unlock, true, nil
}
