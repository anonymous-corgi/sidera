package fsutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAtomicWriteFileFallsBackOnChmodEINVAL(t *testing.T) {
	origChmod := chmodFileFunc
	defer func() { chmodFileFunc = origChmod }()

	chmodCalls := 0
	chmodFileFunc = func(_ *os.File, perm os.FileMode) error {
		chmodCalls++
		if perm != 0o600 {
			return &os.PathError{Op: "chmod", Path: "tmp", Err: syscall.EINVAL}
		}
		return nil
	}

	dest := filepath.Join(t.TempDir(), "sub", "manifest.json")
	if err := AtomicWriteFile(dest, []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatalf("expected EINVAL fallback to succeed, got: %v", err)
	}
	if chmodCalls != 1 {
		t.Fatalf("expected 1 chmod attempt, got %d", chmodCalls)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("unexpected written content: err=%v got=%q", err, string(got))
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected fallback file mode 0600, got %#o", info.Mode().Perm())
	}
}

func TestEnsureDirFallsBackTo0700OnEINVAL(t *testing.T) {
	origMkdir := mkdirAllFunc
	defer func() { mkdirAllFunc = origMkdir }()

	var seenPerms []os.FileMode
	mkdirAllFunc = func(path string, perm os.FileMode) error {
		seenPerms = append(seenPerms, perm)
		if perm == 0o755 {
			return &os.PathError{Op: "mkdir", Path: path, Err: syscall.EINVAL}
		}
		return os.MkdirAll(path, perm)
	}

	dir := filepath.Join(t.TempDir(), "nested", "dir")
	if err := EnsureDir(dir, 0o755); err != nil {
		t.Fatalf("expected EnsureDir fallback to 0700 to succeed, got: %v", err)
	}
	if len(seenPerms) != 2 || seenPerms[0] != 0o755 || seenPerms[1] != 0o700 {
		t.Fatalf("expected [0755, 0700] attempts, got %v", seenPerms)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("expected dir created: %v", err)
	}
}

func TestEnsureDirDoesNotRetryOnEPERMOrEACCES(t *testing.T) {
	origMkdir := mkdirAllFunc
	defer func() { mkdirAllFunc = origMkdir }()

	for _, deniedErr := range []error{syscall.EPERM, syscall.EACCES} {
		attempts := 0
		mkdirAllFunc = func(path string, _ os.FileMode) error {
			attempts++
			return &os.PathError{Op: "mkdir", Path: path, Err: deniedErr}
		}

		err := EnsureDir(filepath.Join(t.TempDir(), "denied"), 0o755)
		if !errors.Is(err, deniedErr) {
			t.Fatalf("expected %v, got %v", deniedErr, err)
		}
		if attempts != 1 {
			t.Fatalf("expected EnsureDir not to retry on %v, got %d attempts", deniedErr, attempts)
		}
	}
}

func TestAtomicWriteFileSyncBehavior(t *testing.T) {
	origSync := syncFileFunc
	defer func() { syncFileFunc = origSync }()

	// 1. Tolerates EINVAL from fsync on filesystems that disallow sync.
	syncCalls := 0
	syncFileFunc = func(_ *os.File) error {
		syncCalls++
		return &os.PathError{Op: "sync", Path: "tmp", Err: syscall.EINVAL}
	}
	dest := filepath.Join(t.TempDir(), "file.md")
	if err := AtomicWriteFile(dest, []byte("hello"), 0o644); err != nil {
		t.Fatalf("expected sync EINVAL to be tolerated, got: %v", err)
	}
	if syncCalls < 1 || syncCalls > 2 {
		t.Fatalf("expected 1-2 sync calls (temp file + parent dir), got %d", syncCalls)
	}

	// 2. Propagates real I/O errors from fsync and removes temp file.
	dir := t.TempDir()
	syncFileFunc = func(_ *os.File) error {
		return &os.PathError{Op: "sync", Path: "tmp", Err: syscall.EIO}
	}
	err := AtomicWriteFile(filepath.Join(dir, "fail.md"), []byte("hello"), 0o644)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("expected EIO from sync, got: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no leftover temp files after sync EIO, found %d", len(entries))
	}
}

func TestAcquireFileLockSerializesAndRespectsContext(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "sidera.db.lock")
	unlock1, err := AcquireFileLock(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("acquire lock 1: %v", err)
	}

	// Second acquisition with short timeout must block and fail with DeadlineExceeded.
	ctxShort, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := AcquireFileLock(ctxShort, lockPath); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded while lock held, got: %v", err)
	}

	if err := unlock1(); err != nil {
		t.Fatalf("unlock 1: %v", err)
	}

	// After release, acquisition succeeds immediately.
	unlock2, err := AcquireFileLock(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("acquire lock 2 after unlock: %v", err)
	}
	if err := unlock2(); err != nil {
		t.Fatalf("unlock 2: %v", err)
	}
}
