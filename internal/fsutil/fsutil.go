package fsutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// ErrNotRegular is returned when a path is not a regular file (e.g. FIFO, dir, device).
var ErrNotRegular = errors.New("not a regular file")

func isUnsupported(err error) bool {
	return err != nil && (errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP))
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
	_, err := AtomicWriteFileExactMode(path, data, perm)
	return err
}

// AtomicWriteFileExactMode writes data via temp + fsync + rename with the requested mode.
// If the underlying filesystem refuses chmod (EINVAL/EOPNOTSUPP/EPERM), it falls back to
// 0600 and returns a non-empty chmodWarn so callers can surface the warning.
func AtomicWriteFileExactMode(path string, data []byte, perm os.FileMode) (chmodWarn string, err error) {
	dir := filepath.Dir(path)
	if err := EnsureDir(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".sidera-tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	fail := func(e error) (string, error) {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", e
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if perm != 0 && perm != 0o600 {
		if cerr := tmp.Chmod(perm); cerr != nil {
			if isUnsupported(cerr) || errors.Is(cerr, syscall.EPERM) {
				chmodWarn = fmt.Sprintf("filesystem rejected chmod %04o on %s (%v); kept 0600", perm, filepath.Base(path), cerr)
			} else {
				return fail(cerr)
			}
		}
	}
	if err := tmp.Sync(); err != nil && !isUnsupported(err) {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return chmodWarn, nil
}

// ReadRegularFile safely opens path non-blocking, verifies it is a regular file
// via both Lstat and fstat (so FIFOs/devices never block), and reads up to maxBytes
// (unbounded when maxBytes <= 0).
func ReadRegularFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !lfi.Mode().IsRegular() {
		return nil, lfi, fmt.Errorf("%w: %s (mode %s)", ErrNotRegular, path, lfi.Mode())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fi, fmt.Errorf("%w: %s (mode %s)", ErrNotRegular, path, fi.Mode())
	}
	if maxBytes <= 0 {
		data, err := io.ReadAll(f)
		return data, fi, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fi, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fi, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	return data, fi, nil
}
