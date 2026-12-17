package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func isUnsupported(err error) bool {
	return err != nil && (errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) || isPlatformUnsupported(err))
}

// EnsureDir creates dir (and parents), falling back to 0700 if the FS rejects group/other bits.
func EnsureDir(dir string, perm os.FileMode) error {
	err := os.MkdirAll(dir, perm)
	if err != nil && perm != 0o700 && isUnsupported(err) {
		return os.MkdirAll(dir, 0o700)
	}
	return err
}

// AtomicWriteFile writes data via temp + fsync + rename, preserving existing destination mode if present.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if info, err := os.Stat(path); err == nil && info.Mode().Perm() != 0 {
		perm = info.Mode().Perm()
	}
	return AtomicWriteFileExactMode(path, data, perm)
}

// AtomicWriteFileExactMode writes data via temp + fsync + rename with the exact requested mode.
func AtomicWriteFileExactMode(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := EnsureDir(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sidera-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(e error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return e
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if perm != 0 && perm != 0o600 {
		if err := tmp.Chmod(perm); err != nil && !isUnsupported(err) && !errors.Is(err, syscall.EPERM) {
			return fail(err)
		}
	}
	if err := tmp.Sync(); err != nil && !isUnsupported(err) {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
