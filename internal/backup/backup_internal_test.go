package backup

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"
)

// TestPruneDirProtectsCurrentContentEvenWithStaleMtime verifies Requirement 3:
// pruneDir never deletes the retained current-content copy even when its mtime
// is strictly older than all other copies in the directory.
func TestPruneDirProtectsCurrentContentEvenWithStaleMtime(t *testing.T) {
	bdir := t.TempDir()
	s := &Store{Dir: bdir, Keep: 3, MaxFileBytes: 1024}
	_, eA, _, err := s.CaptureBytes("kb", "stale.md", []byte("version A\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, eB, _, err := s.CaptureBytes("kb", "stale.md", []byte("version B\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, eC, _, err := s.CaptureBytes("kb", "stale.md", []byte("version C\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	// Make A strictly oldest (stale mtime) while C is newest and B is middle.
	tOld := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	tMid := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(eA.Path, tOld, tOld)
	_ = os.Chtimes(eB.Path, tMid, tMid)
	_ = os.Chtimes(eC.Path, tNew, tNew)

	dir, err := s.targetDir("kb", "stale.md")
	if err != nil {
		t.Fatal(err)
	}
	// Prune to keep=2 while protecting stale A (current content): B must be deleted, A and C survive!
	if err := s.pruneDir(dir, 2, map[string]bool{eA.Filename: true}); err != nil {
		t.Fatalf("pruneDir: %v", err)
	}
	entries, err := s.listDesc(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries after prune, got %d: %+v", len(entries), entries)
	}
	if entries[0].Filename != eC.Filename || entries[1].Filename != eA.Filename {
		t.Fatalf("expected [C, stale-A] to survive (B pruned), got %+v", entries)
	}
}

// TestTrueHashCollisionStillRefused verifies that when two distinct intact payloads produce
// the same sha16 prefix, CaptureBytes refuses to overwrite (distinct from corrupt/torn repair).
func TestTrueHashCollisionStillRefused(t *testing.T) {
	orig := sha16Func
	sha16Func = func([]byte) string { return "0123456789abcdef" }
	t.Cleanup(func() { sha16Func = orig })

	bdir := t.TempDir()
	s := &Store{Dir: bdir, Keep: 10, MaxFileBytes: 1024}
	payloadA := []byte("payload-alpha\n")
	payloadB := []byte("payload-bravo\n")
	_, eA, _, err := s.CaptureBytes("kb", "col.md", payloadA, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CaptureBytes("kb", "col.md", payloadB, 0o644); err == nil || !strings.Contains(err.Error(), "hash collision") {
		t.Fatalf("expected true hash collision refusal, got err=%v", err)
	}
	got, _ := os.ReadFile(eA.Path)
	if !bytes.Equal(got, payloadA) {
		t.Fatalf("true collision overwrote copy: got %q", got)
	}
}
