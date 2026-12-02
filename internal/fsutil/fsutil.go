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

// syncFileFunc is overridden only in unit tests to simulate filesystems without fsync.
var syncFileFunc = func(f *os.File) error {
	return f.Sync()
}

// mkdirAllFunc is overridden only in unit tests to simulate restricted filesystems.
var mkdirAllFunc = os.MkdirAll

// isModeUnsupported reports errors where the filesystem itself does not accept
// the requested permission bits (EINVAL/EOPNOTSUPP/ENOTSUP/ErrUnsupported).
// Real permission denials (EACCES/EPERM) are intentionally excluded so EnsureDir
// never retries or masks access-denied failures.
func isModeUnsupported(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	return isPlatformModeRejected(err)
}

// isChmodUnsupported matches filesystems that disallow chmod on a freshly
// created temp file owned by the current process (including vfat/FUSE mounts
// returning EPERM on fchmod, without matching EACCES).
func isChmodUnsupported(err error) bool {
	if isModeUnsupported(err) {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

func isSyncUnsupported(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	return isPlatformSyncUnsupported(err)
}

// EnsureDir creates dir (and parents) with perm, falling back to owner-only
// 0700 only when the filesystem rejects group/other permission bits (EINVAL/EOPNOTSUPP).
func EnsureDir(dir string, perm os.FileMode) error {
	err := mkdirAllFunc(dir, perm)
	if err != nil && perm != 0o700 && isModeUnsupported(err) {
		return mkdirAllFunc(dir, 0o700)
	}
	return err
}

// AtomicWriteFile writes data to path via a temp file + fsync + rename.
// If the underlying filesystem rejects chmod to perm (e.g. owner-only mounts
// returning EINVAL for 0644), it preserves os.CreateTemp's 0600 mode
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
		if err := chmodFileFunc(tmp, targetPerm); err != nil && !isChmodUnsupported(err) {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
	}
	if err := syncFileFunc(tmp); err != nil && !isSyncUnsupported(err) {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	// #64: Best-effort fsync parent directory so the rename is durable across power loss.
	if d, derr := os.Open(dir); derr == nil {
		_ = syncFileFunc(d)
		_ = d.Close()
	}
	return nil
}
