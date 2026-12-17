package fsutil_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
)

func TestAtomicWriteModes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "file.txt")
	if err := fsutil.AtomicWriteFileExactMode(p, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("got mode %04o want 0755", fi.Mode().Perm())
	}
	// AtomicWriteFile preserves existing 0755 mode.
	if err := fsutil.AtomicWriteFile(p, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(p)
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("AtomicWriteFile altered mode to %04o", fi.Mode().Perm())
	}
	// AtomicWriteFileExactMode overwrites mode explicitly.
	if err := fsutil.AtomicWriteFileExactMode(p, []byte("v3"), 0o640); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(p)
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("got mode %04o want 0640", fi.Mode().Perm())
	}
}

func TestConfinedPath(t *testing.T) {
	outer := t.TempDir()
	root := filepath.Join(outer, "root")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	inFile := filepath.Join(root, "docs", "a.md")
	if err := os.WriteFile(inFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outer, "secret.txt")
	if err := os.WriteFile(secret, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "escape.md")); err != nil {
		t.Fatal(err)
	}

	if got, err := fsutil.ConfinedPath(root, "docs/a.md", false); err != nil || filepath.Base(got) != "a.md" {
		t.Fatalf("valid path failed: got=%q err=%v", got, err)
	}
	if _, err := fsutil.ConfinedPath(root, "../secret.txt", true); err == nil {
		t.Fatal("expected traversal rejection")
	}
	if _, err := fsutil.ConfinedPath(root, "/etc/passwd", true); err == nil {
		t.Fatal("expected absolute path rejection")
	}
	if _, err := fsutil.ConfinedPath(root, "escape.md", false); err == nil {
		t.Fatal("expected symlink escape rejection")
	}
	if _, err := fsutil.ConfinedPath(root, "docs/missing.md", true); err != nil {
		t.Fatalf("allowMissing inside root should succeed: %v", err)
	}
}

func TestAcquireFileLockExclusion(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "db.lock")
	var active atomic.Int32
	var overlap atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := fsutil.AcquireFileLock(context.Background(), lockPath)
			if err != nil {
				t.Errorf("AcquireFileLock: %v", err)
				return
			}
			if active.Add(1) > 1 {
				overlap.Store(true)
			}
			time.Sleep(20 * time.Millisecond)
			active.Add(-1)
			_ = unlock()
		}()
	}
	wg.Wait()
	if overlap.Load() {
		t.Fatal("detected concurrent lock overlap")
	}

	// Verify context cancellation while locked.
	unlock, err := fsutil.AcquireFileLock(context.Background(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := fsutil.AcquireFileLock(ctx, lockPath); err == nil {
		t.Fatal("expected timeout error while lock held")
	}
}

func TestCheckLocalDisk(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "local.db")
	if err := fsutil.CheckLocalDisk(dbPath); err != nil {
		t.Fatalf("local temp dir refused: %v", err)
	}
}
