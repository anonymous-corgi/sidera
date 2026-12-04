//go:build linux

package db

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRound4_63_ResolveDanglingSymlinkTarget(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "remote-mount")
	linkDir := filepath.Join(tmp, "local-link-dir")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a dangling symlink (target memory.db does NOT exist yet).
	danglingTarget := filepath.Join(targetDir, "memory.db")
	linkPath := filepath.Join(linkDir, "memory.db")
	if err := os.Symlink(danglingTarget, linkPath); err != nil {
		t.Fatal(err)
	}

	got := resolveSymlinksEvenDangling(linkPath)
	if got != danglingTarget {
		t.Fatalf("#63: expected dangling symlink to resolve to %q, got %q", danglingTarget, got)
	}

	// Also verify relative dangling symlink resolves relative to the link's dir.
	relLink := filepath.Join(linkDir, "rel-memory.db")
	if err := os.Symlink("../remote-mount/sub.db", relLink); err != nil {
		t.Fatal(err)
	}
	wantRel := filepath.Join(targetDir, "sub.db")
	if gotRel := resolveSymlinksEvenDangling(relLink); gotRel != wantRel {
		t.Fatalf("#63: expected relative dangling symlink to resolve to %q, got %q", wantRel, gotRel)
	}

	// Local-disk CheckLocalDisk succeeds cleanly on local tmpdir dangling symlink.
	if err := CheckLocalDisk(linkPath); err != nil {
		t.Fatalf("unexpected CheckLocalDisk error on local temp dir: %v", err)
	}
}
