package fsutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
