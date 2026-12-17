package backup_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/backup"
)

func TestCaptureHistoryShowRestoreAndUndo(t *testing.T) {
	rootDir := t.TempDir()
	backupDir := t.TempDir()
	store := &backup.Store{Dir: backupDir, Keep: 10, MaxFileBytes: 1024 * 1024}

	rel := "docs/guide.md"
	filePath := filepath.Join(rootDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Capture v1 with mode 0755.
	v1 := []byte("# Guide v1\ninitial content\n")
	if err := os.WriteFile(filePath, v1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filePath, 0o755); err != nil {
		t.Fatal(err)
	}
	ok, e1, err := store.CaptureBytes("kb", rel, v1, 0o755)
	if err != nil || !ok {
		t.Fatalf("capture v1: ok=%v err=%v", ok, err)
	}
	// Duplicate capture with unchanged bytes is a no-op.
	okDup, _, err := store.CaptureBytes("kb", rel, v1, 0o755)
	if err != nil || okDup {
		t.Fatalf("expected dedup no-op: ok=%v err=%v", okDup, err)
	}

	// Edit to v2 with mode 0640 and capture.
	v2 := []byte("# Guide v2\nupdated content\n")
	if err := os.WriteFile(filePath, v2, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filePath, 0o640); err != nil {
		t.Fatal(err)
	}
	ok, e2, err := store.CaptureBytes("kb", rel, v2, 0o640)
	if err != nil || !ok {
		t.Fatalf("capture v2: ok=%v err=%v", ok, err)
	}

	hist, err := store.History("kb", rel)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(hist) != 2 || hist[0].SHA8 != e2.SHA8 || hist[1].SHA8 != e1.SHA8 {
		t.Fatalf("unexpected history: %+v", hist)
	}

	// Show by sha8 and by timestamp.
	shown1, _, err := store.Show("kb", rel, e1.SHA8)
	if err != nil || !bytes.Equal(shown1, v1) {
		t.Fatalf("Show by sha8: got=%q err=%v", shown1, err)
	}
	shown2, _, err := store.Show("kb", rel, e2.Timestamp)
	if err != nil || !bytes.Equal(shown2, v2) {
		t.Fatalf("Show by ts: got=%q err=%v", shown2, err)
	}

	// Restore default (previous copy -> v1) and verify bytes + mode 0755.
	res, err := store.Restore("kb", rel, filePath, "")
	if err != nil {
		t.Fatalf("Restore v1: %v", err)
	}
	if res.RestoredFrom.SHA8 != e1.SHA8 {
		t.Fatalf("restored %s want %s", res.RestoredFrom.SHA8, e1.SHA8)
	}
	gotBytes, _ := os.ReadFile(filePath)
	fi, _ := os.Stat(filePath)
	if !bytes.Equal(gotBytes, v1) || fi.Mode().Perm() != 0o755 {
		t.Fatalf("after restore: bytes=%q mode=%04o", gotBytes, fi.Mode().Perm())
	}

	// Restore again (undo!) -> returns to v2 bytes + mode 0640.
	resUndo, err := store.Restore("kb", rel, filePath, "")
	if err != nil {
		t.Fatalf("Restore undo: %v", err)
	}
	if resUndo.RestoredFrom.SHA8 != e2.SHA8 {
		t.Fatalf("undo restored %s want %s", resUndo.RestoredFrom.SHA8, e2.SHA8)
	}
	gotBytes, _ = os.ReadFile(filePath)
	fi, _ = os.Stat(filePath)
	if !bytes.Equal(gotBytes, v2) || fi.Mode().Perm() != 0o640 {
		t.Fatalf("after undo: bytes=%q mode=%04o", gotBytes, fi.Mode().Perm())
	}

	// Uncaptured edit v3 -> Restore captures v3 first, restores v1 (previous distinct), undo restores v3!
	v3 := []byte("# Guide v3\nuncaptured edit\n")
	if err := os.WriteFile(filePath, v3, 0o644); err != nil {
		t.Fatal(err)
	}
	res3, err := store.Restore("kb", rel, filePath, "")
	if err != nil || res3.CapturedCurrent == nil {
		t.Fatalf("Restore with uncaptured edit: res=%+v err=%v", res3, err)
	}
	gotBytes, _ = os.ReadFile(filePath)
	if bytes.Equal(gotBytes, v3) {
		t.Fatalf("expected previous version, still got v3")
	}
	if _, err := store.Restore("kb", rel, filePath, ""); err != nil {
		t.Fatalf("undo back to v3: %v", err)
	}
	gotBytes, _ = os.ReadFile(filePath)
	if !bytes.Equal(gotBytes, v3) {
		t.Fatalf("undo did not restore captured v3: got %q", gotBytes)
	}

	// Deleted file restore recovers newest backup.
	if err := os.Remove(filePath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Restore("kb", rel, filePath, ""); err != nil {
		t.Fatalf("restore deleted file: %v", err)
	}
	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("deleted file not restored: %v", err)
	}
}

func TestPruneAndSkips(t *testing.T) {
	store := &backup.Store{Dir: t.TempDir(), Keep: 10, MaxFileBytes: 128}

	for i := 1; i <= 14; i++ {
		body := []byte(fmt.Sprintf("version %02d\n", i))
		if ok, _, err := store.CaptureBytes("kb", "note.md", body, 0o644); err != nil || !ok {
			t.Fatalf("capture %d: ok=%v err=%v", i, ok, err)
		}
	}
	hist, err := store.History("kb", "note.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 10 {
		t.Fatalf("kept %d copies, want 10", len(hist))
	}
	oldest, _, err := store.Show("kb", "note.md", hist[len(hist)-1].Timestamp)
	if err != nil || string(oldest) != "version 05\n" {
		t.Fatalf("oldest kept=%q want version 05", oldest)
	}

	// Skip oversized and binary.
	if ok, _, err := store.CaptureBytes("kb", "big.txt", bytes.Repeat([]byte("a"), 200), 0o644); err != nil || ok {
		t.Fatalf("oversized should skip: ok=%v err=%v", ok, err)
	}
	if ok, _, err := store.CaptureBytes("kb", "bin.dat", []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}, 0o644); err != nil || ok {
		t.Fatalf("binary should skip: ok=%v err=%v", ok, err)
	}
	// Traversal rejected.
	if _, err := store.History("kb", "../escape.md"); !errors.Is(err, backup.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on traversal, got %v", err)
	}
}
