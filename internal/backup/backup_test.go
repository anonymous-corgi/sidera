package backup_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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
	if err != nil || !ok || len(e1.SHA16) != 16 {
		t.Fatalf("capture v1: ok=%v e1=%+v err=%v", ok, e1, err)
	}
	// Duplicate capture with unchanged bytes (already newest) is a no-op.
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
	if len(hist) != 2 || hist[0].Index != 1 || hist[0].SHA16 != e2.SHA16 || hist[1].Index != 2 || hist[1].SHA16 != e1.SHA16 {
		t.Fatalf("unexpected history: %+v", hist)
	}

	// Show by sha prefix, 1-based index, and "previous".
	if shown, _, err := store.Show("kb", rel, e1.SHA16[:8]); err != nil || !bytes.Equal(shown, v1) {
		t.Fatalf("Show by sha prefix: got=%q err=%v", shown, err)
	}
	if shown, _, err := store.Show("kb", rel, "1"); err != nil || !bytes.Equal(shown, v2) {
		t.Fatalf("Show by index 1: got=%q err=%v", shown, err)
	}
	if shown, _, err := store.Show("kb", rel, "previous"); err != nil || !bytes.Equal(shown, v1) {
		t.Fatalf("Show by previous: got=%q err=%v", shown, err)
	}

	// Restore default ("previous" -> v1) and verify bytes + mode 0755 + CurrentAlreadyBackedUp.
	res, err := store.Restore("kb", rel, filePath, "previous")
	if err != nil {
		t.Fatalf("Restore v1: %v", err)
	}
	if res.RestoredFrom.SHA16 != e1.SHA16 || !res.CurrentAlreadyBackedUp {
		t.Fatalf("restored=%+v want sha=%s alreadyBackedUp=true", res, e1.SHA16)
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
	if resUndo.RestoredFrom.SHA16 != e2.SHA16 {
		t.Fatalf("undo restored %s want %s", resUndo.RestoredFrom.SHA16, e2.SHA16)
	}
	gotBytes, _ = os.ReadFile(filePath)
	fi, _ = os.Stat(filePath)
	if !bytes.Equal(gotBytes, v2) || fi.Mode().Perm() != 0o640 {
		t.Fatalf("after undo: bytes=%q mode=%04o", gotBytes, fi.Mode().Perm())
	}

	// Uncaptured edit v3 -> Restore captures v3 first, restores previous distinct, undo restores v3!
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

func TestReSeenContentBumpsMtimeAndCollisionRefused(t *testing.T) {
	bdir := t.TempDir()
	fixed := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	store := &backup.Store{Dir: bdir, Keep: 10, MaxFileBytes: 1024, Now: func() time.Time { return fixed }}

	// A -> B -> A bumps A's mtime so A becomes newest (Index 1), still 2 files total!
	_, eA, _, err := store.CaptureBytes("kb", "cycle.md", []byte("version A"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, eB, _, err := store.CaptureBytes("kb", "cycle.md", []byte("version B"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	hist1, _ := store.History("kb", "cycle.md")
	if len(hist1) != 2 || hist1[0].SHA16 != eB.SHA16 || hist1[1].SHA16 != eA.SHA16 {
		t.Fatalf("expected [B, A], got %+v", hist1)
	}
	okRe, _, _, err := store.CaptureBytes("kb", "cycle.md", []byte("version A"), 0o644)
	if err != nil || !okRe {
		t.Fatalf("re-seeing A should bump mtime: ok=%v err=%v", okRe, err)
	}
	hist2, _ := store.History("kb", "cycle.md")
	if len(hist2) != 2 || hist2[0].SHA16 != eA.SHA16 || hist2[1].SHA16 != eB.SHA16 {
		t.Fatalf("after A->B->A expected [A, B], got %+v", hist2)
	}

	// Corrupted/mismatched copy at <sha16><ext> (bytes do not hash to filename) is treated as absent and repaired atomically!
	newData := []byte("brand-new-payload")
	sum := sha256.Sum256(newData)
	sha16 := hex.EncodeToString(sum[:8])
	colDir := filepath.Join(bdir, "kb", "collide.md")
	if err := os.MkdirAll(colDir, 0o755); err != nil {
		t.Fatal(err)
	}
	colPath := filepath.Join(colDir, sha16+".md")
	origPayload := []byte("existing-corrupt-payload")
	if err := os.WriteFile(colPath, origPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _, _, cerr := store.CaptureBytes("kb", "collide.md", newData, 0o644); cerr != nil || !ok {
		t.Fatalf("expected corrupt copy to be repaired atomically, got ok=%v err=%v", ok, cerr)
	}
	repairedBytes, _ := os.ReadFile(colPath)
	if !bytes.Equal(repairedBytes, newData) {
		t.Fatalf("corrupt copy not repaired: got %q want %q", repairedBytes, newData)
	}

	// Ambiguous sha prefix rejected.
	ambDir := filepath.Join(bdir, "kb", "amb.md")
	_ = os.MkdirAll(ambDir, 0o755)
	_ = os.WriteFile(filepath.Join(ambDir, "aaaa000000000001.md"), []byte("one"), 0o644)
	_ = os.WriteFile(filepath.Join(ambDir, "aaaa000000000002.md"), []byte("two"), 0o644)
	if _, _, err := store.Show("kb", "amb.md", "aaaa"); !errors.Is(err, backup.ErrInvalidInput) {
		t.Fatalf("expected ambiguous ErrInvalidInput, got %v", err)
	}
}

func TestBumpWhenUtimesFailsAndCorruptedCopyRefused(t *testing.T) {
	bdir := t.TempDir()
	rootDir := t.TempDir()

	// 1. Bump when utimes fails (simulated via TouchFunc -> EACCES): falls back to temp+fsync+rename (M1).
	touchCalls := 0
	store := &backup.Store{
		Dir: bdir, Keep: 10, MaxFileBytes: 1024,
		TouchFunc: func(string) error {
			touchCalls++
			return syscall.EACCES
		},
	}
	_, eA, _, err := store.CaptureBytes("kb", "m1.md", []byte("alpha\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, eB, _, err := store.CaptureBytes("kb", "m1.md", []byte("bravo\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	ok, _, _, err := store.CaptureBytes("kb", "m1.md", []byte("alpha\n"), 0o644)
	if err != nil || !ok || touchCalls != 1 {
		t.Fatalf("bump fallback failed: ok=%v touchCalls=%d err=%v", ok, touchCalls, err)
	}
	hist, err := store.History("kb", "m1.md")
	if err != nil || len(hist) != 2 || hist[0].SHA16 != eA.SHA16 || hist[1].SHA16 != eB.SHA16 {
		t.Fatalf("expected [A, B] after utimes-failure rename fallback, got %+v err=%v", hist, err)
	}

	// 2. Restore and history --show refuse a corrupted backup copy (sha256 mismatch) without touching dst.
	dst := filepath.Join(rootDir, "corrupt.md")
	store2 := &backup.Store{Dir: bdir, Keep: 10, MaxFileBytes: 1024}
	_, e1, _, err := store2.CaptureBytes("kb", "corrupt.md", []byte("good-v1\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = store2.CaptureBytes("kb", "corrupt.md", []byte("good-v2\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("good-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Tamper with v1's bytes on disk inside backup store.
	if err := os.WriteFile(e1.Path, []byte("TAMPERED-CORRUPT-BYTES\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store2.Show("kb", "corrupt.md", e1.SHA16); err == nil || !strings.Contains(err.Error(), "corrupted backup copy") {
		t.Fatalf("Show must refuse corrupted copy, got %v", err)
	}
	if _, err := store2.Restore("kb", "corrupt.md", dst, e1.SHA16); err == nil || !strings.Contains(err.Error(), "corrupted backup copy") {
		t.Fatalf("Restore by sha must refuse corrupted copy, got %v", err)
	}
	if _, err := store2.Restore("kb", "corrupt.md", dst, ""); err == nil || !strings.Contains(err.Error(), "corrupted backup copy") {
		t.Fatalf("Restore previous must refuse corrupted copy, got %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "good-v2\n" {
		t.Fatalf("destination was modified despite corrupted backup: got %q", got)
	}

	// 3. Stale-mtime current-content copy survives prune even with future clock-skew siblings.
	sSkew := &backup.Store{Dir: bdir, Keep: 3, MaxFileBytes: 1024}
	_, cA, _, _ := sSkew.CaptureBytes("kb", "skew.md", []byte("ver-A\n"), 0o644)
	_, cB, _, _ := sSkew.CaptureBytes("kb", "skew.md", []byte("ver-B\n"), 0o644)
	_, cC, _, _ := sSkew.CaptureBytes("kb", "skew.md", []byte("ver-C\n"), 0o644)
	staleT := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	futureT := time.Now().UTC().Add(time.Hour)
	_ = os.Chtimes(cA.Path, staleT, staleT)
	_ = os.Chtimes(cB.Path, futureT, futureT)
	_ = os.Chtimes(cC.Path, futureT.Add(time.Minute), futureT.Add(time.Minute))
	sSkew.Keep = 2
	if _, _, _, err := sSkew.CaptureBytes("kb", "skew.md", []byte("ver-A\n"), 0o644); err != nil {
		t.Fatalf("CaptureBytes with stale current copy: %v", err)
	}
	hSkew, err := sSkew.History("kb", "skew.md")
	if err != nil || len(hSkew) != 2 || hSkew[0].SHA16 != cA.SHA16 {
		t.Fatalf("current-content copy ver-A must survive prune as newest: %+v err=%v", hSkew, err)
	}
}

func TestRestoreAtKeepBoundaryAndKeepLoweredUndo(t *testing.T) {
	rootDir := t.TempDir()

	// Case 1 (F1): keep=3, history=[v3,v2,v1], uncaptured v4 on disk, restore v1 -> v1 survives & undo works!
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
	res, err := store.Restore("kb", "note.md", dst, e1.SHA16)
	if err != nil || res.CapturedCurrent == nil {
		t.Fatalf("restore oldest at keep boundary failed: res=%+v err=%v", res, err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "v1\n" {
		t.Fatalf("got %q want v1", got)
	}
	// Undo brings back v4!
	if _, err := store.Restore("kb", "note.md", dst, ""); err != nil {
		t.Fatalf("undo back to v4 failed: %v", err)
	}
	got, _ = os.ReadFile(dst)
	if string(got) != "v4-uncaptured\n" {
		t.Fatalf("undo got %q want v4-uncaptured", got)
	}

	// Case 2 (gpt P0-02): keep lowered (3 -> 2, and direct keep=1) with current ALREADY backed up!
	// History=[C, B, A], current on disk == C -> restore A -> BOTH A and C survive prune -> undo restores C!
	bdir2 := t.TempDir()
	s3 := &backup.Store{Dir: bdir2, Keep: 3, MaxFileBytes: 1024 * 1024}
	dst2 := filepath.Join(rootDir, "lowered.md")
	_, eA, _, _ := s3.CaptureBytes("kb", "lowered.md", []byte("A\n"), 0o644)
	_, _, _, _ = s3.CaptureBytes("kb", "lowered.md", []byte("B\n"), 0o644)
	_, _, _, _ = s3.CaptureBytes("kb", "lowered.md", []byte("C\n"), 0o644)
	if err := os.WriteFile(dst2, []byte("C\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sLower := &backup.Store{Dir: bdir2, Keep: 2, MaxFileBytes: 1024 * 1024}
	rLow, err := sLower.Restore("kb", "lowered.md", dst2, eA.SHA16)
	if err != nil || !rLow.CurrentAlreadyBackedUp {
		t.Fatalf("keep-lowered restore failed: res=%+v err=%v", rLow, err)
	}
	if b, _ := os.ReadFile(dst2); string(b) != "A\n" {
		t.Fatalf("expected A on disk, got %q", b)
	}
	// Actual UNDO must recover C (proving C survived prune)!
	if _, err := sLower.Restore("kb", "lowered.md", dst2, ""); err != nil {
		t.Fatalf("keep-lowered undo failed: %v", err)
	}
	if b, _ := os.ReadFile(dst2); string(b) != "C\n" {
		t.Fatalf("keep-lowered undo got %q want C", b)
	}

	// Case 3 (P1-01): nonexistent selector must NOT mutate history by capturing current file.
	histBefore, _ := sLower.History("kb", "lowered.md")
	if err := os.WriteFile(dst2, []byte("brand-new-unsaved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sLower.Restore("kb", "lowered.md", dst2, "deadbeefcafebabe"); !errors.Is(err, backup.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	histAfter, _ := sLower.History("kb", "lowered.md")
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
	if got, _ := os.ReadFile(dstBig); !bytes.Equal(got, bigCurrent) {
		t.Fatal("undo did not recover oversized current bytes")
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
	if got, _ := os.ReadFile(dstBin); !bytes.Equal(got, binCurrent) {
		t.Fatal("undo did not recover binary current bytes")
	}

	// 3. Keep == 0 still captures current file during restore and undoes!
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
	if got, _ := os.ReadFile(dstZero); string(got) != "current-keep0" {
		t.Fatalf("keep=0 undo got %q", got)
	}
}

func TestConcurrentStoresNeverLoseCopies(t *testing.T) {
	bdir := t.TempDir()
	const writers, files, rounds, keep = 4, 15, 6, 2
	for r := 1; r <= rounds; r++ {
		var wg sync.WaitGroup
		errs := make(chan error, writers*files)
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st := &backup.Store{Dir: bdir, Keep: keep, MaxFileBytes: 1024}
				for f := 0; f < files; f++ {
					rel := fmt.Sprintf("f%02d.md", f)
					data := []byte(fmt.Sprintf("file-%d-round-%d\n", f, r))
					if _, _, _, err := st.CaptureBytes("kb", rel, data, 0o644); err != nil {
						errs <- err
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d concurrent capture error: %v", r, err)
		}
		check := &backup.Store{Dir: bdir, Keep: keep, MaxFileBytes: 1024}
		for f := 0; f < files; f++ {
			rel := fmt.Sprintf("f%02d.md", f)
			hist, err := check.History("kb", rel)
			if err != nil {
				t.Fatal(err)
			}
			wantCount := min(r, keep)
			if len(hist) != wantCount {
				t.Fatalf("round %d %s: got %d copies want %d: %+v", r, rel, len(hist), wantCount, hist)
			}
			curData, _, err := check.Show("kb", rel, "1")
			wantCur := fmt.Sprintf("file-%d-round-%d\n", f, r)
			if err != nil || string(curData) != wantCur {
				t.Fatalf("round %d %s newest=%q want %q (err=%v)", r, rel, curData, wantCur, err)
			}
			if r >= 2 {
				prevData, _, err := check.Show("kb", rel, "2")
				wantPrev := fmt.Sprintf("file-%d-round-%d\n", f, r-1)
				if err != nil || string(prevData) != wantPrev {
					t.Fatalf("round %d %s previous=%q want %q (err=%v)", r, rel, prevData, wantPrev, err)
				}
			}
		}
	}
}

func TestPruneSkipsWhitespaceAndPruneError(t *testing.T) {
	bdir := t.TempDir()
	store := &backup.Store{Dir: bdir, Keep: 10, MaxFileBytes: 128}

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
	oldest, _, err := store.Show("kb", "note.md", "10")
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

	// Exact whitespace preserved in backup keys (P2-06).
	if ok, _, _, err := store.CaptureBytes("kb", "space .md", []byte("with space"), 0o644); err != nil || !ok {
		t.Fatalf("capture whitespace filename: ok=%v err=%v", ok, err)
	}
	if ok, _, _, err := store.CaptureBytes("kb", "space.md", []byte("no space"), 0o644); err != nil || !ok {
		t.Fatalf("capture clean filename: ok=%v err=%v", ok, err)
	}
	hSpace, _ := store.History("kb", "space .md")
	hNoSpace, _ := store.History("kb", "space.md")
	if len(hSpace) != 1 || len(hNoSpace) != 1 || hSpace[0].SHA16 == hNoSpace[0].SHA16 {
		t.Fatalf("whitespace filename collided with trimmed filename: %+v vs %+v", hSpace, hNoSpace)
	}

	// Prune errors other than ENOENT must surface (P2-01).
	if os.Geteuid() != 0 {
		roDir := filepath.Join(bdir, "kb", "pruneerr.md")
		pStore := &backup.Store{Dir: bdir, Keep: 2, MaxFileBytes: 1024}
		_, _, _, _ = pStore.CaptureBytes("kb", "pruneerr.md", []byte("one"), 0o644)
		_, _, _, _ = pStore.CaptureBytes("kb", "pruneerr.md", []byte("two"), 0o644)
		// Plant an extra older copy and freeze dir read-only so pruneDir's os.Remove fails with EACCES.
		oldPath := filepath.Join(roDir, "0000000000000001.md")
		_ = os.WriteFile(oldPath, []byte("zero"), 0o644)
		oldT := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		_ = os.Chtimes(oldPath, oldT, oldT)
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roDir, 0o755) }()
		// Re-capturing existing newest bytes hits writeTempFile EACCES (or prune EACCES); either way errors!
		if _, _, _, perr := pStore.CaptureBytes("kb", "pruneerr.md", []byte("two"), 0o644); perr == nil {
			t.Fatal("expected EACCES error to surface")
		}
	}
}

// TestCorruptBackupCopyRepairedAndSkippedWithWarning is the regression test for v0.6.2 Bug 2
// (fable P1-1, opus P1-2): a torn or corrupted backup copy must not block capture or restore.
func TestCorruptBackupCopyRepairedAndSkippedWithWarning(t *testing.T) {
	bdir := t.TempDir()
	rootDir := t.TempDir()
	store := &backup.Store{Dir: bdir, Keep: 10, MaxFileBytes: 1024}

	dst := filepath.Join(rootDir, "doc.md")
	v1 := []byte("version one intact\n")
	v2 := []byte("version two will be torn\n")
	v3 := []byte("version three also torn\n")

	_, e1, _, err := store.CaptureBytes("kb", "doc.md", v1, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, e2, _, err := store.CaptureBytes("kb", "doc.md", v2, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, e3, _, err := store.CaptureBytes("kb", "doc.md", v3, 0o644)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate torn writes (short/truncated bytes whose sha16 != filename) on BOTH v2 and v3.
	if err := os.WriteFile(e2.Path, []byte("torn"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e3.Path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, v3, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Re-capturing v3 must treat the torn copy as absent and republish it atomically.
	ok, _, _, err := store.CaptureBytes("kb", "doc.md", v3, 0o644)
	if err != nil || !ok {
		t.Fatalf("CaptureBytes must repair torn copy, got ok=%v err=%v", ok, err)
	}
	repaired, err := os.ReadFile(e3.Path)
	if err != nil || !bytes.Equal(repaired, v3) {
		t.Fatalf("repaired copy mismatch: got %q err=%v", repaired, err)
	}

	// Corrupt v3 again, keep v2 corrupt, and restore default ("previous"):
	// Restore must skip corrupt v3 & v2 with warnings, repair v3 on live capture, and restore intact v1!
	if err := os.WriteFile(e3.Path, []byte("corrupt-v3"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := store.Restore("kb", "doc.md", dst, "")
	if err != nil {
		t.Fatalf("Restore must skip corrupt copies and repair current capture, got err=%v", err)
	}
	if res.RestoredFrom.SHA16 != e1.SHA16 {
		t.Fatalf("expected restore from intact v1 (%s), got %s", e1.SHA16, res.RestoredFrom.SHA16)
	}
	if len(res.Warnings) == 0 {
		t.Fatalf("expected warning about skipped corrupted copy, got none: %+v", res)
	}
	gotDst, _ := os.ReadFile(dst)
	if !bytes.Equal(gotDst, v1) {
		t.Fatalf("destination bytes=%q want %q", gotDst, v1)
	}
	repairedAfterRestore, _ := os.ReadFile(e3.Path)
	if !bytes.Equal(repairedAfterRestore, v3) {
		t.Fatalf("live v3 copy was not repaired during restore capture: got %q", repairedAfterRestore)
	}
}
