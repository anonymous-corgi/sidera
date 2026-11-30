package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// chmodFileFunc is overridden only in unit tests to simulate restricted filesystems.
var chmodFileFunc = func(f *os.File, perm os.FileMode) error {
	return f.Chmod(perm)
}

// mkdirAllFunc is overridden only in unit tests to simulate restricted filesystems.
var mkdirAllFunc = os.MkdirAll

func isModeRejected(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EPERM) ||
		errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	return isPlatformModeRejected(err)
}

// EnsureDir creates dir (and parents) with perm, falling back to owner-only
// 0700 on filesystems that reject group/other permission bits (EINVAL/EPERM/EOPNOTSUPP).
func EnsureDir(dir string, perm os.FileMode) error {
	err := mkdirAllFunc(dir, perm)
	if err != nil && perm != 0o700 && isModeRejected(err) {
		return mkdirAllFunc(dir, 0o700)
	}
	return err
}

// AtomicWriteFile writes data to path via a temp file + rename.
// If the underlying filesystem rejects chmod to perm (e.g. owner-only mounts
// returning EINVAL/EPERM for 0644), it preserves os.CreateTemp's 0600 mode
// instead of failing.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := EnsureDir(dir, 0o755); err != nil {
		return err
	}

	targetPerm := perm
	if info, err := os.Stat(path); err == nil && info.Mode().Perm() != 0 {
		targetPerm = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(dir, ".sidera-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if targetPerm != 0 && targetPerm != 0o600 {
		if err := chmodFileFunc(tmp, targetPerm); err != nil && !isModeRejected(err) {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
