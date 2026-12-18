package fsutil_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
)

func TestAtomicWriteModes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "file.txt")
	if warn, err := fsutil.AtomicWriteFileExactMode(p, []byte("v1"), 0o755); err != nil || warn != "" {
		t.Fatalf("AtomicWriteFileExactMode: warn=%q err=%v", warn, err)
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
	if warn, err := fsutil.AtomicWriteFileExactMode(p, []byte("v3"), 0o640); err != nil || warn != "" {
		t.Fatalf("AtomicWriteFileExactMode 0640: warn=%q err=%v", warn, err)
	}
	fi, _ = os.Stat(p)
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("got mode %04o want 0640", fi.Mode().Perm())
	}
}

func TestReadRegularFileRejectsFIFOAndSymlinkAndOversize(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "ok.txt")
	if err := os.WriteFile(reg, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, fi, err := fsutil.ReadRegularFile(reg, 64)
	if err != nil || !bytes.Equal(got, []byte("hello world")) || !fi.Mode().IsRegular() {
		t.Fatalf("ReadRegularFile regular failed: got=%q err=%v", got, err)
	}
	// Oversized file rejected.
	if _, _, err := fsutil.ReadRegularFile(reg, 5); err == nil {
		t.Fatal("expected oversize rejection")
	}
	// Symlink rejected.
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(reg, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fsutil.ReadRegularFile(link, 64); err == nil {
		t.Fatal("expected symlink rejection")
	}
	// FIFO rejected without blocking.
	fifo := filepath.Join(dir, "pipe.md")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, rerr := fsutil.ReadRegularFile(fifo, 64)
		done <- rerr
	}()
	select {
	case rerr := <-done:
		if rerr == nil {
			t.Fatal("expected FIFO rejection")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadRegularFile blocked on FIFO")
	}
}

func TestCleanRelPathExactPreservesWhitespace(t *testing.T) {
	if got := fsutil.CleanRelPathExact("docs/note .md"); got != "docs/note .md" {
		t.Fatalf("got %q want %q", got, "docs/note .md")
	}
	if got := fsutil.CleanRelPathExact("./ notes/a.md "); got != " notes/a.md " {
		t.Fatalf("got %q want %q", got, " notes/a.md ")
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

	// Missing rootAbs under a symlinked ancestor (gemini P0-1): must resolve both rootAbs and target consistently.
	realBase := filepath.Join(outer, "real-base")
	if err := os.MkdirAll(realBase, 0o755); err != nil {
		t.Fatal(err)
	}
	symBase := filepath.Join(outer, "sym-base")
	if err := os.Symlink(realBase, symBase); err != nil {
		t.Fatal(err)
	}
	missingBackupRoot := filepath.Join(symBase, ".sidera", "backup")
	got, err := fsutil.ConfinedPath(missingBackupRoot, "kb/doc.md", true)
	if err != nil {
		t.Fatalf("ConfinedPath with missing root under symlinked ancestor failed: %v", err)
	}
	realBaseResolved, _ := filepath.EvalSymlinks(realBase)
	want := filepath.Join(realBaseResolved, ".sidera", "backup", "kb", "doc.md")
	if got != want {
		t.Fatalf("ConfinedPath got %q want %q", got, want)
	}

	// Transient FS error (chmod 000 ancestor) returns non-nil error from ResolveRootPath instead of silent fallback.
	if os.Geteuid() != 0 {
		lockedParent := filepath.Join(outer, "locked-parent")
		realTarget := filepath.Join(lockedParent, "korgi")
		if err := os.MkdirAll(filepath.Join(realTarget, "kb"), 0o755); err != nil {
			t.Fatal(err)
		}
		symHome := filepath.Join(outer, "sym-korgi")
		if err := os.Symlink(realTarget, symHome); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedParent, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(lockedParent, 0o755) }()
		best, rerr := fsutil.ResolveRootPath(filepath.Join(symHome, "kb"))
		if rerr == nil {
			t.Fatalf("expected non-nil error from ResolveRootPath under chmod 000 ancestor, got best=%q err=nil", best)
		}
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
	// Verify non-blocking TryAcquireFileLock returns false immediately while held, true after release.
	if _, ok, err := fsutil.TryAcquireFileLock(lockPath); err != nil || ok {
		t.Fatalf("expected TryAcquireFileLock false while held, got ok=%v err=%v", ok, err)
	}
	_ = unlock()
	u2, ok, err := fsutil.TryAcquireFileLock(lockPath)
	if err != nil || !ok {
		t.Fatalf("expected TryAcquireFileLock true after release, got ok=%v err=%v", ok, err)
	}
	_ = u2()
}

func TestCheckLocalDisk(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "local.db")
	if err := fsutil.CheckLocalDisk(dbPath); err != nil {
		t.Fatalf("local temp dir refused: %v", err)
	}
}
