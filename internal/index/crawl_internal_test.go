package index

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
)

// TestGraphInvalidationSurvivesPostCommitCancellation verifies gpt P1-09:
// links_computed is durably deleted inside the root target commit transaction,
// so canceling before recomputeLinksAndFamilies repairs the graph on the next
// scan even when all files hit the unchanged fast-path.
func TestGraphInvalidationSurvivesPostCommitCancellation(t *testing.T) {
	home := t.TempDir()
	docA := filepath.Join(home, "kb", "a.md")
	docB := filepath.Join(home, "kb", "b.md")
	_ = os.MkdirAll(filepath.Dir(docA), 0o755)
	_ = os.WriteFile(docA, []byte("# A\nno links yet\n"), 0o644)
	_ = os.WriteFile(docB, []byte("# B\ntarget doc\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "cancel.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

	ctx := context.Background()
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	res1, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res1.LinksIndexed != 0 {
		t.Fatalf("initial discover: res=%+v err=%v", res1, err)
	}

	// Edit a.md to link to b.md, then cancel ctx AFTER root commit and BEFORE graph recompute!
	if err := os.WriteFile(docA, []byte("# A\nnow links to [B](b.md)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	idx.beforeGraphHook = cancel
	_, derr := idx.Discover(cancelCtx, DiscoverOptions{})
	idx.beforeGraphHook = nil
	if derr == nil {
		t.Fatal("expected cancellation error before graph recompute")
	}

	// Verify links_computed marker is durably absent on disk!
	var marker string
	if err := idx.ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaLinksKey).Scan(&marker); err == nil && marker != "" {
		t.Fatalf("expected links_computed invalidated after target commit, still got %q", marker)
	}

	// Next Discover (NO file edits!) must repair links and update b.md's inlink_count to 1!
	res2, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res2.LinksIndexed != 1 {
		t.Fatalf("recovery discover should recompute 1 link, got res=%+v err=%v", res2, err)
	}
	tgtB, err := idx.getTargetByKey(ctx, "kb:b.md")
	if err != nil || tgtB.InlinkCount != 1 {
		t.Fatalf("expected kb:b.md inlink_count=1 after recovery, got %+v err=%v", tgtB, err)
	}
}

// TestReaderNotBlockedByLongDiscover verifies that Open, Recall, Catalog, History,
// and Doctor never block on a running Discover scan (WAL snapshot reads, separate scan lock).
func TestReaderNotBlockedByLongDiscover(t *testing.T) {
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "guide.md")
	_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
	_ = os.WriteFile(docPath, []byte("# Deploy Guide\nnonblocking_reader_probe\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "nonblock.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx := context.Background()
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Start a long Discover paused inside its FS phase (holding <db>.scan.lock, outside DB tx).
	inScan := make(chan struct{})
	releaseScan := make(chan struct{})
	idx.duringScanHook = func() {
		close(inScan)
		<-releaseScan
	}
	scanDone := make(chan error, 1)
	go func() {
		_, derr := idx.Discover(ctx, DiscoverOptions{})
		scanDone <- derr
	}()
	<-inScan

	// Open a fresh handle (like a separate CLI process) and run all readers WHILE Discover is paused!
	start := time.Now()
	readerIdx, err := Open(ctx, cfg)
	if err != nil {
		close(releaseScan)
		t.Fatalf("fresh Open blocked/failed during discover: %v", err)
	}
	defer readerIdx.Close()

	if rec, err := readerIdx.Recall(ctx, RecallRequest{Query: "nonblocking_reader_probe"}); err != nil || len(rec.Targets) != 1 {
		close(releaseScan)
		t.Fatalf("Recall during discover failed: %+v err=%v", rec, err)
	}
	if cat, err := readerIdx.Catalog(ctx, CatalogRequest{View: "l0"}); err != nil || len(cat.Roots) != 1 {
		close(releaseScan)
		t.Fatalf("Catalog during discover failed: %+v err=%v", cat, err)
	}
	if hist, err := readerIdx.History(ctx, "kb:guide.md", ""); err != nil || len(hist.Entries) != 1 {
		close(releaseScan)
		t.Fatalf("History during discover failed: %+v err=%v", hist, err)
	}
	if doc, err := readerIdx.Doctor(ctx); err != nil || !doc.IntegrityOK {
		close(releaseScan)
		t.Fatalf("Doctor during discover failed: %+v err=%v", doc, err)
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		close(releaseScan)
		t.Fatalf("readers took %v during running discover (expected < 500ms)", elapsed)
	}

	close(releaseScan)
	if err := <-scanDone; err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
}

// TestNoOpScanSingleStatAndZeroBackupReaddir verifies that a no-op rescan executes
// <= 1 lstat per file and 0 backup-dir readdirs when the 24h full verify isn't due,
// and repairs a missing copy once 24h has elapsed.
func TestNoOpScanSingleStatAndZeroBackupReaddir(t *testing.T) {
	home := t.TempDir()
	const indexedFiles = 6
	for i := 0; i < indexedFiles; i++ {
		p := filepath.Join(home, "kb", fmt.Sprintf("doc%d.md", i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(fmt.Sprintf("# Doc %d\ncontent %d\n", i, i)), 0o644)
	}
	// Also include a backup-only script, a depth-7 file, and a binary file.
	shPath := filepath.Join(home, "kb", "scripts", "run.sh")
	deepPath := filepath.Join(home, "kb", "a", "b", "c", "d", "e", "f", "deep.md")
	binPath := filepath.Join(home, "kb", "img.bin")
	for _, f := range []struct {
		p string
		b []byte
	}{
		{shPath, []byte("#!/bin/sh\necho ok\n")},
		{deepPath, []byte("# Deep\nbackup only\n")},
		{binPath, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}},
	} {
		_ = os.MkdirAll(filepath.Dir(f.p), 0o755)
		_ = os.WriteFile(f.p, f.b, 0o644)
	}
	const totalFiles = indexedFiles + 3

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "fast.db")
	cfg.ScanWorkers = 4
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx := context.Background()
	curNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	idx.SetClock(func() time.Time { return curNow })

	// Scan 1: indexes & backs up everything, sets last_full_verify_at.
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	// Sleep past the 50ms coarse-ctime racy window, then refresh stat_checked_ns once.
	time.Sleep(65 * time.Millisecond)
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Scan 3 (within 24h): attach counters and assert <= 1 lstat per file AND 0 backup readdirs!
	var lstatCalls, backupReaddirs atomic.Int64
	idx.lstatFn = func(p string) (os.FileInfo, error) {
		lstatCalls.Add(1)
		return os.Lstat(p)
	}
	idx.backups.ListHook = func(string) {
		backupReaddirs.Add(1)
	}

	curNow = curNow.Add(1 * time.Hour)
	resNoOp, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || resNoOp.IndexedCount != indexedFiles || resNoOp.BackupsCaptured != 0 {
		t.Fatalf("no-op discover unexpected: %+v err=%v", resNoOp, err)
	}
	if got := lstatCalls.Load(); got > totalFiles {
		t.Fatalf("no-op scan did %d lstats for %d files (want <= %d)", got, totalFiles, totalFiles)
	}
	if got := backupReaddirs.Load(); got != 0 {
		t.Fatalf("no-op scan within 24h did %d backup-dir readdirs (want 0)", got)
	}

	// Delete doc0.md's backup copy out-of-band, advance clock >= 24h -> full verify runs and repairs it!
	doc0BackupDir := filepath.Join(home, ".sidera", "backup", "kb", "doc0.md")
	if err := os.RemoveAll(doc0BackupDir); err != nil {
		t.Fatal(err)
	}
	backupReaddirs.Store(0)
	curNow = curNow.Add(24 * time.Hour)
	resVer, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || resVer.BackupsCaptured != 1 {
		t.Fatalf("24h full verify should repair missing copy: res=%+v err=%v", resVer, err)
	}
	if backupReaddirs.Load() == 0 {
		t.Fatal("expected backup-dir verification reads on 24h tick")
	}
}

// TestAutoScanSkipsWhenBusyOrRecent verifies auto-scan coordination via last_scan_at and try-lock.
func TestAutoScanSkipsWhenBusyOrRecent(t *testing.T) {
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\nhello\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "auto.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	ctx := context.Background()
	curNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	idx.SetClock(func() time.Time { return curNow })

	// 1. Complete a scan -> auto-scan tick within interval skips quietly.
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	curNow = curNow.Add(1 * time.Minute)
	resSkipRecent, ran, err := idx.AutoScanTick(ctx, 5*time.Minute)
	if err != nil || ran || resSkipRecent.Status != "skipped" {
		t.Fatalf("expected recent auto-scan to skip: res=%+v ran=%v err=%v", resSkipRecent, ran, err)
	}

	// 2. Advance past interval while another scan holds scan.lock -> AutoScanTick skips non-blocking!
	curNow = curNow.Add(10 * time.Minute)
	inScan := make(chan struct{})
	releaseScan := make(chan struct{})
	idx.duringScanHook = func() {
		close(inScan)
		<-releaseScan
	}
	scanDone := make(chan error, 1)
	go func() {
		_, derr := idx.Discover(ctx, DiscoverOptions{})
		scanDone <- derr
	}()
	<-inScan

	idx2, err := Open(ctx, cfg)
	if err != nil {
		close(releaseScan)
		t.Fatal(err)
	}
	defer idx2.Close()
	idx2.SetClock(func() time.Time { return curNow })
	resSkipBusy, ranBusy, err := idx2.AutoScanTick(ctx, 5*time.Minute)
	if err != nil || ranBusy || resSkipBusy.Status != "skipped" {
		close(releaseScan)
		t.Fatalf("expected busy auto-scan to skip: res=%+v ran=%v err=%v", resSkipBusy, ranBusy, err)
	}

	close(releaseScan)
	if err := <-scanDone; err != nil {
		t.Fatal(err)
	}
	idx.duringScanHook = nil

	// 3. Advance past interval again with no scan running -> AutoScanTick executes!
	curNow = curNow.Add(10 * time.Minute)
	resRan, ranNow, err := idx2.AutoScanTick(ctx, 5*time.Minute)
	if err != nil || !ranNow || resRan.Status != "ok" {
		t.Fatalf("expected auto-scan to run after interval: res=%+v ran=%v err=%v", resRan, ranNow, err)
	}
}
