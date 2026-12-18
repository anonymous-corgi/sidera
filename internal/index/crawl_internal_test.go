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
	if hist, err := readerIdx.History(ctx, docPath, ""); err != nil || len(hist.Entries) != 1 {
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

	// 4. Advance by exactly 1 interval even when previous scan took time -> must run (A1, not 2x cadence).
	curNow = curNow.Add(5 * time.Minute)
	resOnTime, ranOnTime, err := idx2.AutoScanTick(ctx, 5*time.Minute)
	if err != nil || !ranOnTime || resOnTime.Status != "ok" {
		t.Fatalf("expected auto-scan to run at 1x interval: res=%+v ran=%v err=%v", resOnTime, ranOnTime, err)
	}
}

// TestRecallAndCatalogWithMissingLinksMarkerReadZeroFiles verifies A2:
// when links_computed is absent, Recall and Catalog serve existing links without
// triggering a graph recompute or reading root files; the next Discover repairs them.
func TestRecallAndCatalogWithMissingLinksMarkerReadZeroFiles(t *testing.T) {
	home := t.TempDir()
	kbDir := filepath.Join(home, "kb")
	docA := filepath.Join(kbDir, "a.md")
	docB := filepath.Join(kbDir, "b.md")
	docC := filepath.Join(kbDir, "c.md")
	_ = os.MkdirAll(kbDir, 0o755)
	_ = os.WriteFile(docA, []byte("# Alpha\nalpha_probe links to [Beta](b.md)\n"), 0o644)
	_ = os.WriteFile(docB, []byte("# Beta\nbeta_probe doc\n"), 0o644)
	_ = os.WriteFile(docC, []byte("# Gamma\ngamma_probe doc\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "a2-reader.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

	ctx := context.Background()
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Edit b.md on disk (adding a link to c.md) and remove links_computed.
	// With root files present & readable, Recall and Catalog must still read 0 files:
	// neither setting links_computed nor picking up the new b -> c link.
	if err := os.WriteFile(docB, []byte("# Beta\nbeta_probe now links to [Gamma](c.md)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.rw.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, metaLinksKey); err != nil {
		t.Fatal(err)
	}

	rec, err := idx.Recall(ctx, RecallRequest{Query: "alpha_probe"})
	if err != nil || len(rec.Targets) != 1 {
		t.Fatalf("Recall with missing marker failed: %+v err=%v", rec, err)
	}
	cat, err := idx.Catalog(ctx, CatalogRequest{View: "targets"})
	if err != nil || len(cat.Targets) != 3 {
		t.Fatalf("Catalog with missing marker failed: %+v err=%v", cat, err)
	}
	if got := readMetaStr(ctx, idx.ro, metaLinksKey); got != "" {
		t.Fatalf("Recall/Catalog must not set links_computed, got %q", got)
	}
	if tgtB, err := idx.getTargetByKey(ctx, "kb:b.md"); err != nil || tgtB.InlinkCount != 1 {
		t.Fatalf("expected existing kb:b.md inlink_count=1 preserved, got %+v err=%v", tgtB, err)
	}
	if tgtC, err := idx.getTargetByKey(ctx, "kb:c.md"); err != nil || tgtC.InlinkCount != 0 {
		t.Fatalf("expected kb:c.md inlink_count=0 (0 files read by Recall/Catalog), got %+v err=%v", tgtC, err)
	}

	// Even with the root directory moved away, Recall still succeeds without touching root files.
	kbAside := filepath.Join(home, "kb.aside")
	if err := os.Rename(kbDir, kbAside); err != nil {
		t.Fatal(err)
	}
	if rec2, err := idx.Recall(ctx, RecallRequest{Query: "alpha_probe"}); err != nil || len(rec2.Targets) != 1 {
		t.Fatalf("Recall with missing marker & moved root failed: %+v err=%v", rec2, err)
	}
	if err := os.Rename(kbAside, kbDir); err != nil {
		t.Fatal(err)
	}

	// Next Discover repairs links_computed and picks up the b -> c link.
	res, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res.LinksIndexed != 2 {
		t.Fatalf("Discover should repair links (want 2), got %+v err=%v", res, err)
	}
	if got := readMetaStr(ctx, idx.ro, metaLinksKey); got == "" {
		t.Fatal("expected links_computed restored after Discover")
	}
	if tgtC, err := idx.getTargetByKey(ctx, "kb:c.md"); err != nil || tgtC.InlinkCount != 1 {
		t.Fatalf("expected kb:c.md inlink_count=1 after Discover, got %+v err=%v", tgtC, err)
	}
}

// TestStaleGraphRecomputeDoesNotOverwriteNewerGeneration verifies A2's generation guard:
// if a newer scan/root change bumps scan_generation between recompute's snapshot and commit,
// the stale recompute rolls back without overwriting knowledge_links or setting links_computed.
func TestStaleGraphRecomputeDoesNotOverwriteNewerGeneration(t *testing.T) {
	home := t.TempDir()
	_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\n[B](b.md)\n"), 0o644)
	_ = os.WriteFile(filepath.Join(home, "kb", "b.md"), []byte("# B\ntarget\n"), 0o644)

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "a2-gen.db")
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

	ctx := context.Background()
	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate a newer mutating commit landing between recompute's snapshot and write tx.
	idx.beforeGraphCommitHook = func() {
		tx, err := idx.rw.BeginTx(ctx, nil)
		if err != nil {
			t.Errorf("begin bump tx: %v", err)
			return
		}
		defer func() { _ = tx.Rollback() }()
		if err := invalidateGraphTx(ctx, tx); err != nil {
			t.Errorf("invalidateGraphTx: %v", err)
			return
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO knowledge_links (src_type, src_key, dst_key, link_kind) VALUES ('target', 'kb:sentinel.md', 'kb:b.md', 'md_link')`); err != nil {
			t.Errorf("insert sentinel link: %v", err)
			return
		}
		if err := tx.Commit(); err != nil {
			t.Errorf("commit bump tx: %v", err)
		}
	}
	if _, aborted, _, err := idx.recomputeLinksAndFamilies(ctx, nil, schemaVersion, readMetaStr(ctx, idx.ro, metaScanGenKey)); err != nil || !aborted {
		t.Fatalf("stale recompute should abort cleanly: aborted=%v err=%v", aborted, err)
	}
	idx.beforeGraphCommitHook = nil

	// Stale recompute must NOT set links_computed or delete the newer generation's sentinel link.
	if got := readMetaStr(ctx, idx.ro, metaLinksKey); got != "" {
		t.Fatalf("stale recompute set links_computed=%q despite newer scan_generation", got)
	}
	var sentinelCnt int
	if err := idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_links WHERE src_key = 'kb:sentinel.md'`).Scan(&sentinelCnt); err != nil || sentinelCnt != 1 {
		t.Fatalf("stale recompute overwrote newer generation links: sentinelCnt=%d err=%v", sentinelCnt, err)
	}

	// Next Discover sees missing links_computed, recomputes at the latest generation, and marks computed.
	res, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res.LinksIndexed != 1 {
		t.Fatalf("recovery discover: %+v err=%v", res, err)
	}
	if got := readMetaStr(ctx, idx.ro, metaLinksKey); got == "" {
		t.Fatal("expected links_computed restored on matching generation")
	}
}

// TestDiscoverCommitGuardAbortsOnConfigSchemaOrGenerationChange is the regression test for v0.6.2 Bug 3
// (gemini P1-1, opus P1-5, fable P1-2).
func TestDiscoverCommitGuardAbortsOnConfigSchemaOrGenerationChange(t *testing.T) {
	ctx := context.Background()

	// 1. Config change (role_rules) during an in-flight Discover: stale Discover must abort commit (no writes, warning),
	//    and the next Discover with the new config must apply the new role!
	t.Run("config_hash_changed", func(t *testing.T) {
		home := t.TempDir()
		docPath := filepath.Join(home, "kb", "a.md")
		_ = os.MkdirAll(filepath.Dir(docPath), 0o755)
		_ = os.WriteFile(docPath, []byte("# Doc A\nhello\n"), 0o644)

		dbPath := filepath.Join(t.TempDir(), "guard-cfg.db")
		cfgOld := config.Default()
		cfgOld.Home = home
		cfgOld.Database = dbPath
		cfgOld.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "reference"}}
		cfgOld.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

		idxOld, err := Open(ctx, cfgOld)
		if err != nil {
			t.Fatal(err)
		}
		defer idxOld.Close()
		if _, err := idxOld.Discover(ctx, DiscoverOptions{}); err != nil {
			t.Fatal(err)
		}

		// Modify doc so old Discover will try to update/stat-refresh it.
		_ = os.WriteFile(docPath, []byte("# Doc A\nhello updated\n"), 0o644)
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(docPath, future, future)

		cfgNew := cfgOld
		cfgNew.Roots = []config.RootConfig{{
			ID: "kb", Path: "kb", DefaultRole: "reference",
			RoleRules: []config.RoleRuleConfig{{Glob: "*.md", Role: "rule"}},
		}}

		var idxNew *Index
		idxOld.duringScanHook = func() {
			var oerr error
			idxNew, oerr = Open(ctx, cfgNew)
			if oerr != nil {
				t.Errorf("open with new config failed: %v", oerr)
			}
		}
		resOld, err := idxOld.discoverLocked(ctx, DiscoverOptions{})
		idxOld.duringScanHook = nil
		if idxNew != nil {
			defer idxNew.Close()
		}
		if err != nil {
			t.Fatalf("aborted Discover should return retryable warning (nil err), got err=%v", err)
		}
		if resOld.Status != "aborted" || len(resOld.Warnings) == 0 {
			t.Fatalf("expected aborted discover with retryable warning, got %+v", resOld)
		}
		// New-config Discover must re-extract and apply role="rule"!
		if _, err := idxNew.Discover(ctx, DiscoverOptions{}); err != nil {
			t.Fatal(err)
		}
		cat, err := idxNew.Catalog(ctx, CatalogRequest{View: "targets", Limit: 10})
		if err != nil || len(cat.Targets) != 1 || cat.Targets[0].Role != "rule" {
			t.Fatalf("expected role=rule after new-config discover, got %+v err=%v", cat.Targets, err)
		}
	})

	// 2. Another scan_generation committed mid-scan: must abort with zero writes!
	t.Run("scan_generation_changed", func(t *testing.T) {
		home := t.TempDir()
		_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
		_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\nbody\n"), 0o644)

		cfg := config.Default()
		cfg.Home = home
		cfg.Database = filepath.Join(t.TempDir(), "guard-gen.db")
		cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
		cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

		idx, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()

		idx.duringScanHook = func() {
			tx, err := idx.rw.BeginTx(ctx, nil)
			if err != nil {
				t.Errorf("begin tx: %v", err)
				return
			}
			_ = invalidateGraphTx(ctx, tx)
			_ = tx.Commit()
		}
		res, err := idx.discoverLocked(ctx, DiscoverOptions{})
		idx.duringScanHook = nil
		if err != nil || res.Status != "aborted" || len(res.Warnings) == 0 {
			t.Fatalf("expected aborted discover on scan_generation change, got res=%+v err=%v", res, err)
		}
		var cnt int
		_ = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets`).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("aborted discover wrote %d rows to knowledge_targets (want 0)", cnt)
		}
	})

	// 3. Schema version changed mid-scan: must abort with zero writes!
	t.Run("schema_version_changed", func(t *testing.T) {
		home := t.TempDir()
		_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
		_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\nbody\n"), 0o644)

		cfg := config.Default()
		cfg.Home = home
		cfg.Database = filepath.Join(t.TempDir(), "guard-ver.db")
		cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
		cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

		idx, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()

		idx.duringScanHook = func() {
			_, _ = idx.rw.ExecContext(ctx, `PRAGMA user_version = 999`)
		}
		res, err := idx.discoverLocked(ctx, DiscoverOptions{})
		idx.duringScanHook = nil
		if err != nil || res.Status != "aborted" || len(res.Warnings) == 0 {
			t.Fatalf("expected aborted discover on schema version change, got res=%+v err=%v", res, err)
		}
		var cnt int
		_ = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets`).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("aborted discover wrote %d rows despite schema version change", cnt)
		}
	})
}

func TestResolveTargetPathLongestPrefix(t *testing.T) {
	base := t.TempDir()
	parentDir := filepath.Join(base, "docs")
	nestedDir := filepath.Join(parentDir, "nested")
	_ = os.MkdirAll(nestedDir, 0o755)
	idx := &Index{
		cfg: config.Config{
			Roots: []config.RootConfig{
				{ID: "parent", Path: parentDir},
				{ID: "nested", Path: nestedDir},
			},
		},
	}
	root, rel, dst, err := idx.ResolveTargetPath(context.Background(), filepath.Join(nestedDir, "a.md"))
	if err != nil {
		t.Fatalf("ResolveTargetPath nested: %v", err)
	}
	if root.RootID != "nested" || rel != "a.md" || filepath.Base(dst) != "a.md" {
		t.Fatalf("expected longest-prefix root 'nested', got root=%q rel=%q dst=%q", root.RootID, rel, dst)
	}
}

// TestGraphPhaseAbortsOnSchemaOrGenerationDriftAfterPhase3 is the regression test for P1-6:
// validates schema version and post-Phase-3 scan_generation both before reusing scannedBytes
// and inside the graph write transaction, aborting without modifying knowledge_links or links_computed.
func TestGraphPhaseAbortsOnSchemaOrGenerationDriftAfterPhase3(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		atCommit bool // false = beforeGraphHook, true = beforeGraphCommitHook
		bumpVer  bool // true = PRAGMA user_version = 999, false = bump scan_generation
	}{
		{"before_graph_schema_drift", false, true},
		{"before_graph_gen_drift", false, false},
		{"before_graph_commit_schema_drift", true, true},
		{"before_graph_commit_gen_drift", true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
			_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\nSee [B](b.md)\n"), 0o644)
			_ = os.WriteFile(filepath.Join(home, "kb", "b.md"), []byte("# B\ntarget\n"), 0o644)

			cfg := config.Default()
			cfg.Home = home
			cfg.Database = filepath.Join(t.TempDir(), tc.name+".db")
			cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
			cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

			idx, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer idx.Close()

			// Seed a sentinel link so we prove the aborted graph write tx does NOT delete it.
			if _, err := idx.rw.ExecContext(ctx, `INSERT INTO knowledge_links (src_type, src_key, dst_key, link_kind) VALUES ('target', 'kb:sentinel.md', 'kb:b.md', 'md_link')`); err != nil {
				t.Fatal(err)
			}

			hook := func() {
				if tc.bumpVer {
					_, _ = idx.rw.ExecContext(ctx, `PRAGMA user_version = 999`)
					return
				}
				tx, err := idx.rw.BeginTx(ctx, nil)
				if err == nil {
					_ = invalidateGraphTx(ctx, tx)
					_ = tx.Commit()
				}
			}
			if tc.atCommit {
				idx.beforeGraphCommitHook = hook
			} else {
				idx.beforeGraphHook = hook
			}

			res, err := idx.discoverLocked(ctx, DiscoverOptions{})
			idx.beforeGraphHook, idx.beforeGraphCommitHook = nil, nil
			if err != nil {
				t.Fatalf("discoverLocked err=%v", err)
			}
			if res.Status != "aborted" || len(res.Warnings) == 0 {
				t.Fatalf("expected aborted graph phase with warning, got %+v", res)
			}
			if got := readMetaStr(ctx, idx.ro, metaLinksKey); got != "" {
				t.Fatalf("aborted graph phase must not set links_computed, got %q", got)
			}
			var sentinelCnt int
			if err := idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_links WHERE src_key = 'kb:sentinel.md'`).Scan(&sentinelCnt); err != nil || sentinelCnt != 1 {
				t.Fatalf("aborted graph phase deleted sentinel link: count=%d err=%v", sentinelCnt, err)
			}
		})
	}
}

// TestDiscoverRetriesOnceOnAbortAndStopsAfterSecondAbort is the regression test for Item 9:
// Discover retries once automatically on commit abort, succeeds on transient drift, and
// returns status=aborted after 2 attempts on persistent drift (and AutoScanTick handles it cleanly).
func TestDiscoverRetriesOnceOnAbortAndStopsAfterSecondAbort(t *testing.T) {
	ctx := context.Background()

	t.Run("transient_abort_auto_retries_and_succeeds", func(t *testing.T) {
		home := t.TempDir()
		_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
		_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\nretry_ok_probe\n"), 0o644)

		cfg := config.Default()
		cfg.Home = home
		cfg.Database = filepath.Join(t.TempDir(), "retry-ok.db")
		cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
		cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

		idx, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()

		var attempts atomic.Int32
		idx.duringScanHook = func() {
			if attempts.Add(1) == 1 {
				tx, err := idx.rw.BeginTx(ctx, nil)
				if err == nil {
					_ = invalidateGraphTx(ctx, tx)
					_ = tx.Commit()
				}
			}
		}
		res, err := idx.Discover(ctx, DiscoverOptions{})
		idx.duringScanHook = nil
		if err != nil || res.Status != "ok" || res.IndexedCount != 1 {
			t.Fatalf("expected auto-retry to succeed: res=%+v err=%v", res, err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected exactly 2 attempts (initial + 1 retry), got %d", got)
		}
	})

	t.Run("persistent_abort_returns_aborted_after_one_retry", func(t *testing.T) {
		home := t.TempDir()
		_ = os.MkdirAll(filepath.Join(home, "kb"), 0o755)
		_ = os.WriteFile(filepath.Join(home, "kb", "a.md"), []byte("# A\nbody\n"), 0o644)

		cfg := config.Default()
		cfg.Home = home
		cfg.Database = filepath.Join(t.TempDir(), "retry-abort.db")
		cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
		cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}

		idx, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()

		var attempts atomic.Int32
		idx.duringScanHook = func() {
			attempts.Add(1)
			tx, err := idx.rw.BeginTx(ctx, nil)
			if err == nil {
				_ = invalidateGraphTx(ctx, tx)
				_ = tx.Commit()
			}
		}
		res, err := idx.Discover(ctx, DiscoverOptions{})
		if err != nil || res.Status != "aborted" {
			t.Fatalf("expected status=aborted after retry: res=%+v err=%v", res, err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected exactly 2 attempts, got %d", got)
		}

		// AutoScanTick also returns status=aborted without returning a fatal error.
		attempts.Store(0)
		ares, ran, aerr := idx.AutoScanTick(ctx, time.Minute)
		idx.duringScanHook = nil
		if aerr != nil || !ran || ares.Status != "aborted" || attempts.Load() != 2 {
			t.Fatalf("AutoScanTick persistent abort: res=%+v ran=%v err=%v attempts=%d", ares, ran, aerr, attempts.Load())
		}
	})
}

// TestPerRootFullVerifyNotStuckBySkippedRootAndReadsNewestOnly is the regression test for Item 10
// (Fable P2-2): last_full_verify_at is stamped per root so a permanently skipped root does not
// keep healthy roots verifying on every scan, and the 24h verify reads ONLY the newest copy per file.
func TestPerRootFullVerifyNotStuckBySkippedRootAndReadsNewestOnly(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	healthyDir := filepath.Join(home, "healthy")
	_ = os.MkdirAll(healthyDir, 0o755)
	files := make([]string, 4)
	for i := range files {
		files[i] = filepath.Join(healthyDir, fmt.Sprintf("doc-%d.md", i))
		_ = os.WriteFile(files[i], []byte(fmt.Sprintf("# Doc %d\nv1\n", i)), 0o644)
	}

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "per-root-verify.db")
	cfg.Roots = []config.RootConfig{
		{ID: "healthy", Path: "healthy", DefaultRole: "knowledge"},
		{ID: "missing", Path: "nonexistent-root", DefaultRole: "knowledge"},
	}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	idx, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	idx.SetClock(func() time.Time { return now })

	// Create 3 distinct backup versions per file (12 total copies on disk) while 'missing' is always skipped.
	for ver := 1; ver <= 3; ver++ {
		if ver > 1 {
			now = now.Add(time.Minute)
			for i, f := range files {
				_ = os.WriteFile(f, []byte(fmt.Sprintf("# Doc %d\nv%d body\n", i, ver)), 0o644)
				mt := time.Now().Add(time.Duration(ver) * time.Second)
				_ = os.Chtimes(f, mt, mt)
			}
		}
		if ver == 3 {
			// Wait > 50ms before Discover v3 so stat_checked_ns - ctime_ns >= 50ms (statUnchanged fast path).
			time.Sleep(60 * time.Millisecond)
		}
		res, err := idx.Discover(ctx, DiscoverOptions{})
		if err != nil || len(res.SkippedRoots) != 1 || res.SkippedRoots[0] != "missing" {
			t.Fatalf("discover v%d: res=%+v err=%v", ver, res, err)
		}
	}

	var listCalls, readCopyCalls atomic.Int32
	idx.backups.ListHook = func(string) { listCalls.Add(1) }
	idx.backups.ReadCopyHook = func(string) { readCopyCalls.Add(1) }

	// 1. Immediate no-op scan (within 24h, 'missing' still skipped): 0 backup dir reads, 0 copy reads!
	res, err := idx.Discover(ctx, DiscoverOptions{})
	if err != nil || len(res.SkippedRoots) != 1 {
		t.Fatalf("no-op scan 1: res=%+v err=%v", res, err)
	}
	if listCalls.Load() != 0 || readCopyCalls.Load() != 0 {
		t.Fatalf("healthy root should NOT re-verify when another root is skipped: listCalls=%d readCopyCalls=%d", listCalls.Load(), readCopyCalls.Load())
	}

	// 2. Advance clock by 25h so 24h verify is due for 'healthy' ('missing' still skipped):
	//    must read ONLY the newest copy per file (4 copy reads, NOT 4*3=12)!
	now = now.Add(25 * time.Hour)
	res, err = idx.Discover(ctx, DiscoverOptions{})
	if err != nil || len(res.SkippedRoots) != 1 {
		t.Fatalf("24h verify scan: res=%+v err=%v", res, err)
	}
	if listCalls.Load() != 4 || readCopyCalls.Load() != 4 {
		t.Fatalf("24h verify must read only newest copy per file (4 files x 3 versions -> want 4 list, 4 read): list=%d read=%d", listCalls.Load(), readCopyCalls.Load())
	}

	// 3. Immediate follow-up no-op scan ('missing' still skipped): per-root timestamp stamped -> 0 reads!
	listCalls.Store(0)
	readCopyCalls.Store(0)
	if _, err := idx.Discover(ctx, DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	if listCalls.Load() != 0 || readCopyCalls.Load() != 0 {
		t.Fatalf("follow-up scan after 24h verify should do 0 reads: list=%d read=%d", listCalls.Load(), readCopyCalls.Load())
	}

	// 4. Corrupt the newest copy of doc-0.md, advance 25h -> 24h verify detects & repairs it!
	hist, err := idx.History(ctx, files[0], "")
	if err != nil || len(hist.Entries) != 3 {
		t.Fatalf("history doc-0: %+v err=%v", hist, err)
	}
	if err := os.WriteFile(hist.Entries[0].Path, []byte("torn copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	res, err = idx.Discover(ctx, DiscoverOptions{})
	if err != nil || res.BackupsCaptured != 1 {
		t.Fatalf("expected 24h verify to repair 1 corrupt copy, got res=%+v err=%v", res, err)
	}
	if show, err := idx.History(ctx, files[0], "1"); err != nil || show.Content != "# Doc 0\nv3 body\n" {
		t.Fatalf("repaired copy mismatch: %+v err=%v", show, err)
	}
}
