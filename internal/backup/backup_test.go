package backup_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	ok, e1, _, err := store.CaptureBytes("kb", rel, v1, 0o755)
	if err != nil || !ok {
		t.Fatalf("capture v1: ok=%v err=%v", ok, err)
	}
	// Duplicate capture with unchanged bytes is a no-op.
	okDup, _, _, err := store.CaptureBytes("kb", rel, v1, 0o755)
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
	ok, e2, _, err := store.CaptureBytes("kb", rel, v2, 0o640)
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

	// Restore default (previous copy -> v1) and verify bytes + mode 0755 + CurrentAlreadyBackedUp.
	res, err := store.Restore("kb", rel, filePath, "")
	if err != nil {
		t.Fatalf("Restore v1: %v", err)
	}
	if res.RestoredFrom.SHA8 != e1.SHA8 || !res.CurrentAlreadyBackedUp {
		t.Fatalf("restored=%+v want sha=%s alreadyBackedUp=true", res, e1.SHA8)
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

func TestRestoreAtKeepBoundaryProtectsSelectedCopy(t *testing.T) {
	// Case 1 (F1): keep=3, history=[v1,v2,v3], uncaptured v4 on disk, restore v1 -> v1 must NOT be pruned.
	rootDir := t.TempDir()
	store := &backup.Store{Dir: t.TempDir(), Keep: 3, MaxFileBytes: 1024 * 1024}
	dst := filepath.Join(rootDir, "note.md")
	var e1 backup.Entry
	for i, s := range []string{"v1\n", "v2\n", "v3\n"} {
		_, e, _, err := store.CaptureBytes("kb", "note.md", []byte(s), 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			e1 = e
		}
	}
	if err := os.WriteFile(dst, []byte("v4-uncaptured\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := store.Restore("kb", "note.md", dst, e1.SHA8)
	if err != nil {
		t.Fatalf("restore oldest at keep boundary failed: %v", err)
	}
	if res.CapturedCurrent == nil {
		t.Fatal("expected v4 to be captured before restore")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "v1\n" {
		t.Fatalf("got %q want v1", got)
	}

	// Case 2 (P1-01): keep=1, history=[v1], uncaptured v2 on disk -> default restore succeeds & undoes to v2!
	store1 := &backup.Store{Dir: t.TempDir(), Keep: 1, MaxFileBytes: 1024 * 1024}
	dst1 := filepath.Join(rootDir, "one.md")
	if _, _, _, err := store1.CaptureBytes("kb", "one.md", []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst1, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store1.Restore("kb", "one.md", dst1, ""); err != nil {
		t.Fatalf("keep=1 default restore failed: %v", err)
	}
	got1, _ := os.ReadFile(dst1)
	if string(got1) != "orig\n" {
		t.Fatalf("keep=1 got %q want orig", got1)
	}
	if _, err := store1.Restore("kb", "one.md", dst1, ""); err != nil {
		t.Fatalf("keep=1 undo failed: %v", err)
	}
	got1, _ = os.ReadFile(dst1)
	if string(got1) != "edited\n" {
		t.Fatalf("keep=1 undo got %q want edited", got1)
	}

	// Case 3 (P1-01): nonexistent selector must NOT mutate history by capturing current file.
	histBefore, _ := store1.History("kb", "one.md")
	if err := os.WriteFile(dst1, []byte("brand-new-unsaved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store1.Restore("kb", "one.md", dst1, "deadbeef"); !errors.Is(err, backup.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	histAfter, _ := store1.History("kb", "one.md")
	if len(histAfter) != len(histBefore) {
		t.Fatalf("bad selector mutated history: before=%d after=%d", len(histBefore), len(histAfter))
	}
}

func TestRestoreRefusesUnwritableBackupAndNonRegularDestination(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0555")
	}
	rootDir := t.TempDir()
	bdir := t.TempDir()
	store := &backup.Store{Dir: bdir, Keep: 10, MaxFileBytes: 1024 * 1024}

	dst := filepath.Join(rootDir, "doc.md")
	if _, _, _, err := store.CaptureBytes("kb", "doc.md", []byte("old-version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("precious-new-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Make target backup subdir read-only so pre-restore capture fails -> dst MUST stay unchanged (F2/P0-02).
	subDir := filepath.Join(bdir, "kb", "doc.md")
	if err := os.Chmod(subDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(subDir, 0o755) }()

	if _, err := store.Restore("kb", "doc.md", dst, ""); err == nil {
		t.Fatal("expected restore failure when backup dir is read-only")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "precious-new-edit\n" {
		t.Fatalf("destination was modified despite capture failure: got %q", got)
	}
	_ = os.Chmod(subDir, 0o755)

	// Non-regular destination (symlink) refused without modifying symlink or target (P0-02).
	realTarget := filepath.Join(rootDir, "real.md")
	_ = os.WriteFile(realTarget, []byte("untouched\n"), 0o644)
	symDst := filepath.Join(rootDir, "sym.md")
	if err := os.Symlink(realTarget, symDst); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.CaptureBytes("kb", "sym.md", []byte("backup-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Restore("kb", "sym.md", symDst, ""); !errors.Is(err, backup.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for symlink destination, got %v", err)
	}
	realGot, _ := os.ReadFile(realTarget)
	if string(realGot) != "untouched\n" {
		t.Fatalf("symlink target was modified: %q", realGot)
	}
}

func TestRestoreCapturesCurrentIgnoringSkipRules(t *testing.T) {
	rootDir := t.TempDir()
	bdir := t.TempDir()
	// Tiny MaxFileBytes (32B) to test oversized + binary capture during restore (F6/P0-02).
	store := &backup.Store{Dir: bdir, Keep: 10, MaxFileBytes: 32}

	// 1. Oversized current file captured during restore and undoable.
	dstBig := filepath.Join(rootDir, "big.md")
	if _, _, _, err := store.CaptureBytes("kb", "big.md", []byte("small-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	bigCurrent := bytes.Repeat([]byte("X"), 128)
	if err := os.WriteFile(dstBig, bigCurrent, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := store.Restore("kb", "big.md", dstBig, "")
	if err != nil || res.CapturedCurrent == nil {
		t.Fatalf("oversized current capture failed: res=%+v err=%v", res, err)
	}
	if _, err := store.Restore("kb", "big.md", dstBig, ""); err != nil {
		t.Fatalf("undo oversized failed: %v", err)
	}
	gotBig, _ := os.ReadFile(dstBig)
	if !bytes.Equal(gotBig, bigCurrent) {
		t.Fatalf("undo did not recover oversized current bytes")
	}

	// 2. Binary current file captured during restore and undoable.
	dstBin := filepath.Join(rootDir, "bin.md")
	if _, _, _, err := store.CaptureBytes("kb", "bin.md", []byte("text-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	binCurrent := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}
	if err := os.WriteFile(dstBin, binCurrent, 0o644); err != nil {
		t.Fatal(err)
	}
	resBin, err := store.Restore("kb", "bin.md", dstBin, "")
	if err != nil || resBin.CapturedCurrent == nil {
		t.Fatalf("binary current capture failed: res=%+v err=%v", resBin, err)
	}
	if _, err := store.Restore("kb", "bin.md", dstBin, ""); err != nil {
		t.Fatalf("undo binary failed: %v", err)
	}
	gotBin, _ := os.ReadFile(dstBin)
	if !bytes.Equal(gotBin, binCurrent) {
		t.Fatalf("undo did not recover binary current bytes")
	}

	// 3. Keep == 0 still captures current file during restore!
	storeZero := &backup.Store{Dir: bdir, Keep: 0, MaxFileBytes: 32}
	dstZero := filepath.Join(rootDir, "zero.md")
	if _, _, _, err := store.CaptureBytes("kb", "zero.md", []byte("saved-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstZero, []byte("current-keep0"), 0o644); err != nil {
		t.Fatal(err)
	}
	resZ, err := storeZero.Restore("kb", "zero.md", dstZero, "")
	if err != nil || resZ.CapturedCurrent == nil {
		t.Fatalf("keep=0 restore did not capture current: res=%+v err=%v", resZ, err)
	}
	if _, err := storeZero.Restore("kb", "zero.md", dstZero, ""); err != nil {
		t.Fatalf("keep=0 undo failed: %v", err)
	}
	gotZ, _ := os.ReadFile(dstZero)
	if string(gotZ) != "current-keep0" {
		t.Fatalf("keep=0 undo got %q", gotZ)
	}
}

func TestPruneCollapsesAdjacentDuplicatesAndFullByteDedup(t *testing.T) {
	bdir := t.TempDir()
	fixed := time.Date(2026, 12, 17, 10, 0, 0, 123456, time.UTC) // sub-microsecond ns=456
	store := &backup.Store{Dir: bdir, Keep: 3, MaxFileBytes: 1024, Now: func() time.Time { return fixed }}

	// Sub-microsecond truncation ordering: two rapid distinct captures must strictly advance (P1-03).
	_, eA, _, err := store.CaptureBytes("kb", "dup.md", []byte("alpha"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, eB, _, err := store.CaptureBytes("kb", "dup.md", []byte("beta"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if !(eA.Timestamp < eB.Timestamp) {
		t.Fatalf("timestamps did not strictly advance on same-microsecond clock: %s vs %s", eA.Timestamp, eB.Timestamp)
	}

	// Simulate concurrent sessions writing two adjacent identical copies of "beta" (F10/P1-03).
	subDir := filepath.Join(bdir, "kb", "dup.md")
	dupName := fmt.Sprintf("20261217T100001.000000Z_%s.md", eB.SHA8)
	if err := os.WriteFile(filepath.Join(subDir, dupName), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Capturing "gamma" triggers pruneDir -> collapses the duplicate "beta" (keeping earliest eB) and retains alpha, beta, gamma (len==3).
	fixed = fixed.Add(2 * time.Second)
	if _, _, _, err := store.CaptureBytes("kb", "dup.md", []byte("gamma"), 0o644); err != nil {
		t.Fatal(err)
	}
	hist, err := store.History("kb", "dup.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 3 {
		t.Fatalf("expected 3 unique versions after duplicate collapse, got %d: %+v", len(hist), hist)
	}
	if hist[1].Timestamp != eB.Timestamp || hist[2].Timestamp != eA.Timestamp {
		t.Fatalf("expected earliest beta (%s) and alpha (%s) preserved, got %+v", eB.Timestamp, eA.Timestamp, hist)
	}

	// Full-byte comparison on sha8+size collision (P1-02):
	// Plant an existing copy whose filename claims the same sha8 and same size as newData, but different bytes.
	newData := []byte("new-bytes-123456")
	sum := sha256.Sum256(newData)
	newSHA8 := hex.EncodeToString(sum[:4])
	colDir := filepath.Join(bdir, "kb", "collide.md")
	if err := os.MkdirAll(colDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeOld := []byte("old-bytes-999999") // exact same length (16)
	if err := os.WriteFile(filepath.Join(colDir, fmt.Sprintf("20261217T090000.000000Z_%s.md", newSHA8)), fakeOld, 0o644); err != nil {
		t.Fatal(err)
	}
	captured, _, _, err := store.CaptureBytes("kb", "collide.md", newData, 0o644)
	if err != nil || !captured {
		t.Fatalf("expected capture despite matching sha8+size with different bytes: captured=%v err=%v", captured, err)
	}
	// Selecting by the colliding sha8 must error as ambiguous because the two copies differ in bytes.
	if _, _, err := store.Show("kb", "collide.md", newSHA8); !errors.Is(err, backup.ErrInvalidInput) {
		t.Fatalf("expected ambiguous selector ErrInvalidInput, got %v", err)
	}

	// Exact whitespace preserved in backup paths (P2-06).
	if ok, _, _, err := store.CaptureBytes("kb", "space .md", []byte("with space"), 0o644); err != nil || !ok {
		t.Fatalf("capture whitespace filename: ok=%v err=%v", ok, err)
	}
	if ok, _, _, err := store.CaptureBytes("kb", "space.md", []byte("no space"), 0o644); err != nil || !ok {
		t.Fatalf("capture clean filename: ok=%v err=%v", ok, err)
	}
	hSpace, _ := store.History("kb", "space .md")
	hNoSpace, _ := store.History("kb", "space.md")
	if len(hSpace) != 1 || len(hNoSpace) != 1 || hSpace[0].SHA8 == hNoSpace[0].SHA8 {
		t.Fatalf("whitespace filename collided with trimmed filename: %+v vs %+v", hSpace, hNoSpace)
	}

	// Prune errors other than ENOENT must surface (Item 7/P2-01).
	if os.Geteuid() != 0 {
		roDir := filepath.Join(bdir, "kb", "pruneerr.md")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		pStore := &backup.Store{Dir: bdir, Keep: 1, MaxFileBytes: 1024}
		_, _, _, _ = pStore.CaptureBytes("kb", "pruneerr.md", []byte("one"), 0o644)
		// Plant an extra older copy and freeze dir read-only so pruneDir's os.Remove fails with EACCES.
		_ = os.WriteFile(filepath.Join(roDir, "20200101T000000.000000Z_00000001.md"), []byte("zero"), 0o644)
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roDir, 0o755) }()
		if _, _, _, perr := pStore.CaptureBytes("kb", "pruneerr.md", []byte("one"), 0o644); perr == nil {
			t.Fatal("expected prune EACCES error to surface")
		}
	}
}

func TestPruneAndSkips(t *testing.T) {
	store := &backup.Store{Dir: t.TempDir(), Keep: 10, MaxFileBytes: 128}

	for i := 1; i <= 14; i++ {
		body := []byte(fmt.Sprintf("version %02d\n", i))
		if ok, _, _, err := store.CaptureBytes("kb", "note.md", body, 0o644); err != nil || !ok {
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
	if ok, _, _, err := store.CaptureBytes("kb", "big.txt", bytes.Repeat([]byte("a"), 200), 0o644); err != nil || ok {
		t.Fatalf("oversized should skip: ok=%v err=%v", ok, err)
	}
	if ok, _, _, err := store.CaptureBytes("kb", "bin.dat", []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}, 0o644); err != nil || ok {
		t.Fatalf("binary should skip: ok=%v err=%v", ok, err)
	}
	// Traversal rejected.
	if _, err := store.History("kb", "../escape.md"); !errors.Is(err, backup.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on traversal, got %v", err)
	}
}
