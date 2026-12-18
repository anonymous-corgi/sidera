package index_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/internal/index"
	_ "modernc.org/sqlite"
)

func writeDoc(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeTestConfig(t *testing.T, home string, roots ...config.RootConfig) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Home = home
	cfg.Database = filepath.Join(t.TempDir(), "index.db")
	cfg.Roots = roots
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}
	return cfg
}

func TestDBOwnershipSafetyMismatchAndRebuild(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "docs", "hello.md"), "# Hello World\nsearchable alpha token\n")

	makeCfg := func(h, db string) config.Config {
		cfg := config.Default()
		cfg.Home = h
		cfg.Database = db
		cfg.Roots = []config.RootConfig{{ID: "kb", Path: "docs", DefaultRole: "knowledge"}}
		cfg.Backup.AutoScan = 0
		return cfg
	}

	inodeOf := func(p string) uint64 {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		return fsutil.StatIdentity(fi).Inode
	}

	// 0. 0-byte file at database path is initialized in place (N4).
	emptyDB := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(emptyDB, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyIno := inodeOf(emptyDB)
	idxEmpty, err := index.Open(ctx, makeCfg(home, emptyDB))
	if err != nil {
		t.Fatalf("Open on 0-byte DB failed: %v", err)
	}
	if gotIno := inodeOf(emptyDB); gotIno != emptyIno {
		t.Fatalf("0-byte DB was unlinked instead of initialized in place: ino %d != %d", gotIno, emptyIno)
	}
	_ = idxEmpty.Close()

	// 1. Foreign text file is NEVER unlinked by Open or OpenForRebuild (F3/P0-01).
	foreignPath := filepath.Join(t.TempDir(), "notes.txt")
	foreignBytes := []byte("important personal notes that must never be deleted\n")
	if err := os.WriteFile(foreignPath, foreignBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	foreignIno := inodeOf(foreignPath)
	if _, err := index.Open(ctx, makeCfg(home, foreignPath)); err == nil || !strings.Contains(err.Error(), "move it aside") {
		t.Fatalf("expected actionable error for foreign file, got %v", err)
	}
	if _, err := index.OpenForRebuild(ctx, makeCfg(home, foreignPath)); err == nil {
		t.Fatal("OpenForRebuild must refuse non-sidera text file")
	}
	gotForeign, err := os.ReadFile(foreignPath)
	if err != nil || string(gotForeign) != string(foreignBytes) || inodeOf(foreignPath) != foreignIno {
		t.Fatalf("foreign file was modified or unlinked: got=%q err=%v", gotForeign, err)
	}

	// 2. Unrelated SQLite DB is refused without deletion.
	otherSQLite := filepath.Join(t.TempDir(), "other.db")
	raw, err := sql.Open("sqlite", otherSQLite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE user_data(v TEXT); INSERT INTO user_data VALUES ('keep');`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	if _, err := index.Open(ctx, makeCfg(home, otherSQLite)); err == nil {
		t.Fatal("expected refusal for unrelated SQLite DB")
	}
	if _, err := index.OpenForRebuild(ctx, makeCfg(home, otherSQLite)); err == nil {
		t.Fatal("OpenForRebuild must refuse unrelated SQLite DB")
	}
	rawCheck, _ := sql.Open("sqlite", otherSQLite)
	var kept string
	if err := rawCheck.QueryRow(`SELECT v FROM user_data`).Scan(&kept); err != nil || kept != "keep" {
		t.Fatalf("unrelated SQLite DB was harmed: kept=%q err=%v", kept, err)
	}
	_ = rawCheck.Close()

	// 3. Legacy v0.5 DB is refused with migration doc hint and NOT deleted.
	legacyDB := filepath.Join(t.TempDir(), "v05.db")
	rawLeg, _ := sql.Open("sqlite", legacyDB)
	if _, err := rawLeg.Exec(`CREATE TABLE sidera_meta(key TEXT PRIMARY KEY, value TEXT); CREATE TABLE memories(id TEXT); PRAGMA user_version = 7;`); err != nil {
		t.Fatal(err)
	}
	_ = rawLeg.Close()
	if _, err := index.Open(ctx, makeCfg(home, legacyDB)); err == nil || !strings.Contains(err.Error(), "docs/migrating-from-0.5.md") {
		t.Fatalf("expected legacy v0.5 migration hint, got %v", err)
	}
	if _, err := os.Stat(legacyDB); err != nil {
		t.Fatalf("legacy DB was deleted: %v", err)
	}

	// 4. Owned Sidera cache with mismatched user_version rebuilds TRANSACTIONALLY IN PLACE (same inode, no unlink!).
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	idx, err := index.Open(ctx, makeCfg(home, dbPath))
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()
	dbIno := inodeOf(dbPath)

	rawOwned, _ := sql.Open("sqlite", dbPath)
	if _, err := rawOwned.Exec(`PRAGMA user_version = 601;`); err != nil {
		t.Fatal(err)
	}
	_ = rawOwned.Close()
	idxRebuilt, err := index.Open(ctx, makeCfg(home, dbPath))
	if err != nil {
		t.Fatalf("Open on owned Sidera version mismatch failed: %v", err)
	}
	if inodeOf(dbPath) != dbIno {
		t.Fatal("version-mismatch rebuild unlinked DB instead of transactional in-place rebuild")
	}
	doc, err := idxRebuilt.Doctor(ctx)
	if err != nil || doc.SchemaVersion != 603 || !doc.FTS5Ready || !doc.TrigramReady || !doc.IntegrityOK || !doc.BackupWritable {
		t.Fatalf("unexpected doctor after version rebuild: %+v err=%v", doc, err)
	}
	_ = idxRebuilt.Close()

	// 5. Home mismatch refused by both Open and OpenForRebuild without deleting DB (Item 3/P0-04).
	otherHome := t.TempDir()
	if _, err := index.Open(ctx, makeCfg(otherHome, dbPath)); err == nil || !strings.Contains(err.Error(), "belongs to sidera home") {
		t.Fatalf("expected home mismatch error, got %v", err)
	}
	if _, err := index.OpenForRebuild(ctx, makeCfg(otherHome, dbPath)); err == nil {
		t.Fatal("OpenForRebuild must refuse another home's DB")
	}

	// 6. DB inspection-error paths do NOT unlink (gpt P0-01):
	// (a) Canceled context during Open/OpenForRebuild never unlinks DB.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := index.Open(canceledCtx, makeCfg(home, dbPath)); err == nil {
		t.Fatal("expected error on canceled context")
	}
	if _, err := index.OpenForRebuild(canceledCtx, makeCfg(home, dbPath)); err == nil {
		t.Fatal("expected error on canceled OpenForRebuild")
	}
	if inodeOf(dbPath) != dbIno {
		t.Fatal("transient canceled Open unlinked DB")
	}

	// (b) Missing sidera_meta['home'] (unverifiable owner) refused without unlinking even on OpenForRebuild!
	unownedDB := filepath.Join(t.TempDir(), "nohome.db")
	idxTmp, err := index.Open(ctx, makeCfg(home, unownedDB))
	if err != nil {
		t.Fatal(err)
	}
	_ = idxTmp.Close()
	unownedIno := inodeOf(unownedDB)
	rawNoHome, _ := sql.Open("sqlite", unownedDB)
	_, _ = rawNoHome.Exec(`DELETE FROM sidera_meta WHERE key = 'home';`)
	_ = rawNoHome.Close()
	if _, err := index.Open(ctx, makeCfg(home, unownedDB)); err == nil || !strings.Contains(err.Error(), "move it aside") {
		t.Fatalf("expected owner verification failure, got %v", err)
	}
	if _, err := index.OpenForRebuild(ctx, makeCfg(home, unownedDB)); err == nil || !strings.Contains(err.Error(), "move it aside") {
		t.Fatalf("OpenForRebuild must refuse DB with missing home meta, got %v", err)
	}
	if inodeOf(unownedDB) != unownedIno {
		t.Fatal("unverifiable DB was unlinked")
	}

	// 7. Verified owned Sidera cache with dropped table: ordinary Open refuses, OpenForRebuild recreates IN PLACE!
	rawDrop, _ := sql.Open("sqlite", dbPath)
	if _, err := rawDrop.Exec(`DROP TABLE targets_fts;`); err != nil {
		t.Fatal(err)
	}
	_ = rawDrop.Close()
	if _, err := index.Open(ctx, makeCfg(home, dbPath)); err == nil || !strings.Contains(err.Error(), "discover --rebuild") {
		t.Fatalf("ordinary Open must refuse broken Sidera cache naming discover --rebuild, got %v", err)
	}
	idxRec, err := index.OpenForRebuild(ctx, makeCfg(home, dbPath))
	if err != nil {
		t.Fatalf("OpenForRebuild on verified owned Sidera cache failed: %v", err)
	}
	defer idxRec.Close()
	if inodeOf(dbPath) != dbIno {
		t.Fatal("OpenForRebuild unlinked DB instead of transactional in-place rebuild")
	}
	resp, err := idxRec.Recall(ctx, index.RecallRequest{Query: "alpha"})
	if err != nil || len(resp.Targets) != 1 {
		t.Fatalf("Recall after OpenForRebuild failed: resp=%+v err=%v", resp, err)
	}
}

func TestRootRenamePathSwapAndLikeEscaping(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "dirA", "a.md"), "# Doc A\nalpha_root_doc\n")
	writeDoc(t, filepath.Join(home, "dirB", "b.md"), "# Doc B\nSee [c](c.md).\n")
	writeDoc(t, filepath.Join(home, "dirB", "c.md"), "# Doc C\nbeta_root_doc\n")

	dbPath := filepath.Join(t.TempDir(), "swap.db")
	openWith := func(roots ...config.RootConfig) *index.Index {
		t.Helper()
		cfg := config.Default()
		cfg.Home = home
		cfg.Database = dbPath
		cfg.Roots = roots
		cfg.Backup.AutoScan = 0
		idx, err := index.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("Open(%+v): %v", roots, err)
		}
		return idx
	}

	// Start with root IDs `a_1` and `ab1` (tests LIKE wildcard escaping of `_`, F22).
	idx := openWith(
		config.RootConfig{ID: "a_1", Path: "dirA", DefaultRole: "knowledge"},
		config.RootConfig{ID: "ab1", Path: "dirB", DefaultRole: "reference"},
	)
	res, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || res.LinksIndexed < 1 {
		t.Fatalf("initial discover: res=%+v err=%v", res, err)
	}
	_ = idx.Close()

	// Rename `a_1` -> `renamed` pointing at the same `dirA` (Item 5/F7).
	// Removing `a_1` must NOT delete `ab1`'s links (F22).
	idx2 := openWith(
		config.RootConfig{ID: "renamed", Path: "dirA", DefaultRole: "knowledge"},
		config.RootConfig{ID: "ab1", Path: "dirB", DefaultRole: "reference"},
	)
	raw, _ := sql.Open("sqlite", dbPath)
	var ab1Links int
	_ = raw.QueryRow(`SELECT count(*) FROM knowledge_links WHERE src_key LIKE 'ab1:%'`).Scan(&ab1Links)
	_ = raw.Close()
	if ab1Links < 1 {
		t.Fatalf("deleting root a_1 erroneously wiped ab1 links (LIKE '_' not escaped)")
	}
	if _, err := idx2.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatalf("discover after rename: %v", err)
	}
	_ = idx2.Close()

	// Swap paths between the two roots (`renamed` <-> `ab1`, Item 5/F7).
	idx3 := openWith(
		config.RootConfig{ID: "renamed", Path: "dirB", DefaultRole: "reference"},
		config.RootConfig{ID: "ab1", Path: "dirA", DefaultRole: "knowledge"},
	)
	defer idx3.Close()
	if _, err := idx3.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatalf("discover after path swap: %v", err)
	}
	r, err := idx3.Recall(ctx, index.RecallRequest{Query: "alpha_root_doc"})
	if err != nil || len(r.Targets) != 1 || r.Targets[0].RootID != "ab1" {
		t.Fatalf("expected alpha_root_doc under swapped root ab1, got %+v err=%v", r, err)
	}
}

func TestBackupDecoupledFromIndexDepthAndFailuresReported(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "shallow.md"), "# Shallow\nindexed_token\n")
	writeDoc(t, filepath.Join(home, "kb", "a", "b", "c", "d", "e", "f", "deep.md"), "# Deep\ndeep_unindexed_token\n")
	writeDoc(t, filepath.Join(home, "kb", "scripts", "tool.sh"), "#!/bin/sh\necho hi\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	res, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	// Only shallow.md is indexed (depth 1); deep.md (depth 7) and tool.sh are NOT indexed.
	if res.IndexedCount != 1 {
		t.Fatalf("indexed=%d want 1", res.IndexedCount)
	}
	if r, _ := idx.Recall(ctx, index.RecallRequest{Query: "deep_unindexed_token"}); len(r.Targets) != 0 {
		t.Fatalf("deep file should not be indexed: %+v", r.Targets)
	}
	// Both deep.md and tool.sh ARE backed up (Item 6/F4)!
	if hDeep, err := idx.History(ctx, "kb:a/b/c/d/e/f/deep.md", ""); err != nil || len(hDeep.Entries) != 1 {
		t.Fatalf("deep file should be backed up: entries=%+v err=%v", hDeep.Entries, err)
	}
	if hSh, err := idx.History(ctx, "kb:scripts/tool.sh", ""); err != nil || len(hSh.Entries) != 1 {
		t.Fatalf(".sh file should be backed up: entries=%+v err=%v", hSh.Entries, err)
	}

	// Unwritable backup dir -> BackupFailures > 0, Status == "partial", Doctor BackupWritable == false (Item 7/F8).
	if os.Geteuid() != 0 {
		roHome := t.TempDir()
		writeDoc(t, filepath.Join(roHome, "kb", "x.md"), "# X\nhello\n")
		roBackup := filepath.Join(t.TempDir(), "ro-backup")
		if err := os.MkdirAll(roBackup, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roBackup, 0o755) }()

		cfgRO := makeTestConfig(t, roHome, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
		cfgRO.Backup.Dir = roBackup
		idxRO, err := index.Open(ctx, cfgRO)
		if err != nil {
			t.Fatal(err)
		}
		defer idxRO.Close()

		dRes, err := idxRO.Discover(ctx, index.DiscoverOptions{})
		if err != nil {
			t.Fatalf("Discover with RO backup should return partial result: %v", err)
		}
		if dRes.BackupFailures == 0 || dRes.Status != "partial" {
			t.Fatalf("expected backup_failures>0 and status=partial, got %+v", dRes)
		}
		doc, err := idxRO.Doctor(ctx)
		if err != nil || doc.BackupWritable {
			t.Fatalf("expected Doctor BackupWritable=false, got %+v err=%v", doc, err)
		}
	}
}

func TestUnchangedScanFastPathAndConfigChangeInvalidation(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	docA := filepath.Join(home, "kb", "a.md")
	docB := filepath.Join(home, "kb", "b.md")
	writeDoc(t, docA, "# Doc A\nLinks to [B](b.md).\n")
	writeDoc(t, docB, "# Doc B\nTarget body.\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "reference"})
	t1 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	curTime := t1

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	idx.SetClock(func() time.Time { return curTime })
	res1, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || res1.IndexedCount != 2 || res1.LinksIndexed < 1 {
		t.Fatalf("discover 1: res=%+v err=%v", res1, err)
	}

	// Advance clock and rescan without modifying any file -> updated_at must NOT change (Item 9/F16/P1-07).
	curTime = t1.Add(10 * time.Minute)
	res2, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || res2.IndexedCount != 2 || res2.LinksIndexed != res1.LinksIndexed {
		t.Fatalf("discover 2: res=%+v err=%v", res2, err)
	}
	cat, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 10})
	if err != nil || len(cat.Targets) != 2 {
		t.Fatal(err)
	}
	for _, tgt := range cat.Targets {
		if tgt.UpdatedAt != t1.Format(time.RFC3339) {
			t.Fatalf("unchanged target %s had updated_at=%s want %s", tgt.TargetKey, tgt.UpdatedAt, t1.Format(time.RFC3339))
		}
	}

	// Edit ONLY docB (with a distinct mtime) -> only docB's updated_at advances!
	curTime = t1.Add(20 * time.Minute)
	writeDoc(t, docB, "# Doc B\nTarget body updated.\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docB, future, future)
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	cat2, _ := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 10})
	byKey := map[string]index.Target{}
	for _, tgt := range cat2.Targets {
		byKey[tgt.TargetKey] = tgt
	}
	if byKey["kb:a.md"].UpdatedAt != t1.Format(time.RFC3339) {
		t.Fatalf("unchanged a.md updated_at changed to %s", byKey["kb:a.md"].UpdatedAt)
	}
	if byKey["kb:b.md"].UpdatedAt != curTime.Format(time.RFC3339) {
		t.Fatalf("edited b.md updated_at=%s want %s", byKey["kb:b.md"].UpdatedAt, curTime.Format(time.RFC3339))
	}
	_ = idx.Close()

	// Changing role_rules invalidates the mtime fast-path on reopen and re-indexes with the new role!
	cfg.Roots[0].RoleRules = []config.RoleRuleConfig{{Glob: "a.md", Role: "rule"}}
	idx2, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()
	if _, err := idx2.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	cat3, _ := idx2.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 10})
	for _, tgt := range cat3.Targets {
		if tgt.TargetKey == "kb:a.md" && tgt.Role != "rule" {
			t.Fatalf("expected a.md role=rule after role_rules update, got %q", tgt.Role)
		}
	}
}

func TestFIFODoesNotHangDiscoverOrLinkRecompute(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	docA := filepath.Join(home, "kb", "a.md")
	docB := filepath.Join(home, "kb", "b.md")
	writeDoc(t, docA, "# A\ninitial\n")
	writeDoc(t, docB, "# B\ninitial\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace previously indexed a.md with a FIFO and edit b.md to trigger link recompute (Item 10/P1-04).
	if err := os.Remove(docA); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(docA, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	writeDoc(t, docB, "# B\nchanged body triggering link recompute\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docB, future, future)

	done := make(chan error, 1)
	go func() {
		_, derr := idx.Discover(ctx, index.DiscoverOptions{})
		done <- derr
	}()
	select {
	case derr := <-done:
		if derr != nil {
			t.Fatalf("Discover failed with FIFO present: %v", derr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Discover blocked on FIFO")
	}
}

func TestRoleRulesFirstMatchAndFrontmatterOverride(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "runbooks", "oncall.md"), "# Oncall\nescalation rule\n")
	writeDoc(t, filepath.Join(home, "kb", "facts", "inventory.md"), "# Inventory\nstateful fact sheet\n")
	writeDoc(t, filepath.Join(home, "kb", "facts", "override.md"), "---\nrole: domain\nvolatility: evergreen\n---\n# Override\nfrontmatter wins\n")

	cfg := makeTestConfig(t, home, config.RootConfig{
		ID: "kb", Path: "kb", DefaultRole: "reference",
		RoleRules: []config.RoleRuleConfig{
			{Glob: "runbooks/**", Role: "rule"},
			{Glob: "runbooks/oncall.md", Role: "reference"}, // second match must NOT win
			{Glob: "facts/**", Role: "knowledge", KnowledgeKind: "fact_sheet", Volatility: "stateful"},
		},
	})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	cat, _ := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 10})
	byKey := map[string]index.Target{}
	for _, tgt := range cat.Targets {
		byKey[tgt.TargetKey] = tgt
	}
	if byKey["kb:runbooks/oncall.md"].Role != "rule" {
		t.Fatalf("first-match role_rule failed: %+v", byKey["kb:runbooks/oncall.md"])
	}
	inv := byKey["kb:facts/inventory.md"]
	if inv.Role != "knowledge" || inv.KnowledgeKind != "fact_sheet" || inv.Volatility != "stateful" {
		t.Fatalf("facts role_rule failed: %+v", inv)
	}
	ov := byKey["kb:facts/override.md"]
	if ov.Role != "domain" || ov.Volatility != "evergreen" || ov.KnowledgeKind != "fact_sheet" {
		t.Fatalf("frontmatter override of role_rule failed: %+v", ov)
	}
}

func TestCrawlFrontmatterLinksFamiliesAndSubassets(t *testing.T) {
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "skills", "deploy", "SKILL.md"), `---
name: deploy_tool
description: Automated rollout runbook for production services
tags: [ops, release]
aliases: [rollout-helper]
authority_weight: 1.5
canonical_status: canonical
verified_at: 2026-12-01T00:00:00Z
---
# Deploy Tool
See [architecture](../../docs/arch-design.md) and hosts-inventory.md.
`)
	writeDoc(t, filepath.Join(home, "kb", "skills", "deploy", "refs", "canary.md"), `---
title: Canary Checklist
---
# Canary Checklist
Unique zebra_canary_step instructions for progressive rollout.
`)
	writeDoc(t, filepath.Join(home, "kb", "docs", "arch-design.md"), `---
title: Architecture Design
tags: [design]
---
# Architecture Design
System architecture overview linking [[hosts-inventory]].
`)
	writeDoc(t, filepath.Join(home, "kb", "docs", "hosts-inventory.md"), "# Hosts Inventory\nProduction host list.\n")
	writeDoc(t, filepath.Join(home, "kb", "docs", "policy-v1.md"), "# Policy v1\nLegacy guideline quartz.\n")
	writeDoc(t, filepath.Join(home, "kb", "docs", "policy-v2.md"), "# Policy v2\nCurrent guideline quartz.\n")
	writeDoc(t, filepath.Join(home, "kb", "docs", "README.md"), "# Knowledge Base\nOverview.\n")
	writeDoc(t, filepath.Join(home, "kb", "evolution", "ignored.md"), "# Ignored\nnever_index_me\n")
	writeDoc(t, filepath.Join(home, "kb", ".hidden.md"), "# Hidden\nnever_index_hidden\n")

	cfg := makeTestConfig(t, home, config.RootConfig{
		ID: "kb", Path: "kb", DefaultRole: "reference", Exclude: []string{"evolution/**"},
	})
	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	res, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if res.IndexedCount != 7 {
		t.Fatalf("indexed=%d want 7 (excluded evolution/ and .hidden.md)", res.IndexedCount)
	}
	if res.LinksIndexed < 2 {
		t.Fatalf("expected >= 2 extracted links, got %d", res.LinksIndexed)
	}

	cat, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]index.Target{}
	for _, tgt := range cat.Targets {
		byKey[tgt.TargetKey] = tgt
	}
	skill := byKey["kb:skills/deploy/SKILL.md"]
	if skill.Role != "skill" || skill.Title != "deploy_tool" || skill.CanonicalStatus != "canonical" || skill.AuthorityWeight != 1.5 {
		t.Fatalf("unexpected SKILL.md target: %+v", skill)
	}
	sub := byKey["kb:skills/deploy/refs/canary.md"]
	if sub.ParentSkillKey != "kb:skills/deploy/SKILL.md" {
		t.Fatalf("subasset parent_skill_key=%q want kb:skills/deploy/SKILL.md", sub.ParentSkillKey)
	}
	if byKey["kb:docs/README.md"].Role != "knowledge" {
		t.Fatalf("README.md role=%q want knowledge", byKey["kb:docs/README.md"].Role)
	}
	inv := byKey["kb:docs/hosts-inventory.md"]
	if inv.KnowledgeKind != "fact_sheet" || inv.Volatility != "stateful" || inv.InlinkCount < 2 {
		t.Fatalf("hosts-inventory metadata/inlinks unexpected: %+v", inv)
	}
	if byKey["kb:docs/policy-v1.md"].CanonicalStatus != "superseded_heuristic" || byKey["kb:docs/policy-v1.md"].SupersededBy != "kb:docs/policy-v2.md" {
		t.Fatalf("version family heuristic unexpected: %+v", byKey["kb:docs/policy-v1.md"])
	}

	rSub, err := idx.Recall(ctx, index.RecallRequest{Query: "zebra_canary_step", Explain: true})
	if err != nil || len(rSub.Targets) == 0 || rSub.Targets[0].TargetKey != "kb:skills/deploy/SKILL.md" {
		t.Fatalf("subasset collapse failed: %+v err=%v", rSub.Targets, err)
	}
	if len(rSub.Targets[0].MatchedSubassets) != 1 || rSub.Targets[0].ScoreBreakdown == nil || !rSub.Targets[0].ScoreBreakdown.LiftedFromSubasset {
		t.Fatalf("expected lifted subasset explain: %+v", rSub.Targets[0])
	}

	if rEx, _ := idx.Recall(ctx, index.RecallRequest{Query: "never_index_me"}); len(rEx.Targets) != 0 {
		t.Fatalf("excluded file recalled: %+v", rEx.Targets)
	}
	if rHid, _ := idx.Recall(ctx, index.RecallRequest{Query: "never_index_hidden"}); len(rHid.Targets) != 0 {
		t.Fatalf("dotfile recalled: %+v", rHid.Targets)
	}
}

func TestRecallEnglishCJKShortPathFiltersAndExplain(t *testing.T) {
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "r1", "coffee.md"), "---\ntitle: 咖啡豆的偏好画像\ntags: [lifestyle, cjk]\n---\n# 咖啡豆偏好\n偏好浅烘埃塞俄比亚手冲咖啡。\n")
	writeDoc(t, filepath.Join(home, "r1", "lock.md"), "---\ntitle: Go 锁使用规范\ntags: [golang]\nrole: rule\n---\n# 锁\n避免在持有锁时发起远程 RPC。\n")
	writeDoc(t, filepath.Join(home, "r2", "deploy.md"), "---\ntitle: Deployment Runbook\ntags: [ops]\n---\n# Deployment\nRollout procedure for staging and prod.\n")
	writeDoc(t, filepath.Join(home, "r1", "deploy.md"), "---\ntitle: Alt Deploy Notes\n---\n# Alt Deploy\nSecondary deploy checklist.\n")

	cfg := makeTestConfig(t, home,
		config.RootConfig{ID: "r1", Path: "r1", DefaultRole: "knowledge"},
		config.RootConfig{ID: "r2", Path: "r2", DefaultRole: "reference"},
	)
	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	en, err := idx.Recall(ctx, index.RecallRequest{Query: "rollout procedure", Explain: true})
	if err != nil || len(en.Targets) == 0 || en.Targets[0].TargetKey != "r2:deploy.md" || en.Targets[0].ScoreBreakdown == nil || en.Targets[0].ScoreBreakdown.FinalScore <= 0 {
		t.Fatalf("English recall/explain failed: %+v err=%v", en, err)
	}
	cjk, err := idx.Recall(ctx, index.RecallRequest{Query: "咖啡豆的偏好"})
	if err != nil || len(cjk.Targets) == 0 || cjk.Targets[0].TargetKey != "r1:coffee.md" {
		t.Fatalf("CJK recall failed: %+v err=%v", cjk, err)
	}
	shortCJK, err := idx.Recall(ctx, index.RecallRequest{Query: "锁"})
	if err != nil || len(shortCJK.Targets) == 0 || shortCJK.Targets[0].TargetKey != "r1:lock.md" {
		t.Fatalf("short CJK recall failed: %+v err=%v", shortCJK, err)
	}
	byPath, err := idx.Recall(ctx, index.RecallRequest{Query: "r2:deploy.md"})
	if err != nil || len(byPath.Targets) == 0 || byPath.Targets[0].TargetKey != "r2:deploy.md" {
		t.Fatalf("root:path recall failed: %+v err=%v", byPath, err)
	}
	byRoot, err := idx.Recall(ctx, index.RecallRequest{Query: "deploy", Root: "r1"})
	if err != nil || len(byRoot.Targets) != 1 || byRoot.Targets[0].RootID != "r1" {
		t.Fatalf("root filter failed: %+v err=%v", byRoot, err)
	}
	byRole, err := idx.Recall(ctx, index.RecallRequest{Query: "锁", Role: "rule"})
	if err != nil || len(byRole.Targets) != 1 || byRole.Targets[0].Role != "rule" {
		t.Fatalf("role filter failed: %+v err=%v", byRole, err)
	}
	byTag, err := idx.Recall(ctx, index.RecallRequest{Query: "咖啡", Tags: []string{"CJK"}})
	if err != nil || len(byTag.Targets) != 1 || byTag.Targets[0].TargetKey != "r1:coffee.md" {
		t.Fatalf("tag filter failed: %+v err=%v", byTag, err)
	}
	sym, err := idx.Recall(ctx, index.RecallRequest{Query: "??? !!!"})
	if err != nil || len(sym.Targets) != 0 || sym.Meta["query_ignored"] == nil {
		t.Fatalf("symbol-only query unexpected: %+v err=%v", sym, err)
	}
}

func TestCatalogBootstrapViewsChangedSinceAndTruncated(t *testing.T) {
	home := t.TempDir()
	oldFile := filepath.Join(home, "kb", "old.md")
	newFile := filepath.Join(home, "kb", "new.md")
	writeDoc(t, oldFile, "---\ntitle: Old Doc\ndescription: Legacy description for index\n---\nOld body.\n")
	writeDoc(t, newFile, "---\ntitle: New Doc\ndescription: Fresh description for index\n---\nNew body.\n")

	baseNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	_ = os.Chtimes(oldFile, baseNow.Add(-72*time.Hour), baseNow.Add(-72*time.Hour))
	_ = os.Chtimes(newFile, baseNow.Add(-2*time.Hour), baseNow.Add(-2*time.Hour))

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	idx.SetClock(func() time.Time { return baseNow })

	// Catalog bootstraps empty DB automatically without calling Discover first (F12)!
	l0, err := idx.Catalog(ctx, index.CatalogRequest{View: "l0", MaxTokens: 500})
	if err != nil || len(l0.Roots) != 1 || l0.Roots[0].TargetCount != 2 || len(l0.Scopes) != 1 {
		t.Fatalf("catalog auto-bootstrap l0 unexpected: %+v err=%v", l0, err)
	}

	// ChangedSince with empty View implies View="targets" (F11)!
	implied, err := idx.Catalog(ctx, index.CatalogRequest{ChangedSince: "24h"})
	if err != nil || implied.View != "targets" || len(implied.Targets) != 1 || implied.Targets[0].TargetKey != "kb:new.md" {
		t.Fatalf("changed-since implied targets failed: %+v err=%v", implied, err)
	}
	// ChangedSince with non-targets View returns ErrInvalidInput (F11)!
	for _, badView := range []string{"l0", "index", "roots"} {
		if _, err := idx.Catalog(ctx, index.CatalogRequest{View: badView, ChangedSince: "24h"}); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for view=%s + changed_since, got %v", badView, err)
		}
	}
	// Targets view sets both Truncated and TargetsTruncated when limit < total (F11)!
	trunc, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 1})
	if err != nil || len(trunc.Targets) != 1 || trunc.TargetsTotal != 2 || !trunc.Truncated || !trunc.TargetsTruncated {
		t.Fatalf("targets truncation flags unexpected: %+v err=%v", trunc, err)
	}

	roots, err := idx.Catalog(ctx, index.CatalogRequest{View: "roots"})
	if err != nil || len(roots.Roots) != 1 || roots.Roots[0].RootID != "kb" {
		t.Fatalf("roots unexpected: %+v err=%v", roots, err)
	}
	catIdx, err := idx.Catalog(ctx, index.CatalogRequest{View: "index", MaxTokens: 30})
	if err != nil || catIdx.TargetsTotal != 2 || !catIdx.Truncated || len(catIdx.IndexEntries) >= 2 {
		t.Fatalf("index max-tokens truncation unexpected: %+v err=%v", catIdx, err)
	}
	catIdxFull, err := idx.Catalog(ctx, index.CatalogRequest{View: "index"})
	if err != nil || len(catIdxFull.IndexEntries) != 2 || catIdxFull.IndexEntries[0].WhenToUse != "Fresh description for index" {
		t.Fatalf("index full unexpected: %+v err=%v", catIdxFull, err)
	}
	week, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", ChangedSince: "7d"})
	if err != nil || len(week.Targets) != 2 {
		t.Fatalf("changed-since 7d unexpected: %+v err=%v", week, err)
	}
}

func TestUnreadableSubtreePreservesEntriesAndRemovedRootDisappears(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root user ignores chmod 000")
	}
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "good", "keep.md"), "# Keep\nstays visible\n")
	writeDoc(t, filepath.Join(home, "kb", "good", "delete_me.md"), "# Delete\ngoes away\n")
	subDir := filepath.Join(home, "kb", "locked")
	writeDoc(t, filepath.Join(subDir, "protected.md"), "# Protected\nsurvives scan error\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	_ = os.Remove(filepath.Join(home, "kb", "good", "delete_me.md"))
	if err := os.Chmod(subDir, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(subDir, 0o755) }()

	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatalf("Discover with unreadable subtree should not fail: %v", err)
	}
	if r, _ := idx.Recall(ctx, index.RecallRequest{Query: "survives"}); len(r.Targets) != 1 {
		t.Fatalf("entry under unreadable subtree should be preserved: %+v", r.Targets)
	}
	if r, _ := idx.Recall(ctx, index.RecallRequest{Query: "goes away"}); len(r.Targets) != 0 {
		t.Fatalf("deleted entry in healthy subtree should be removed: %+v", r.Targets)
	}
	_ = idx.Close()

	cfg.Roots = nil
	idx2, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()
	if r, _ := idx2.Recall(ctx, index.RecallRequest{Query: "stays visible"}); len(r.Targets) != 0 {
		t.Fatalf("removed root targets should not be recallable: %+v", r.Targets)
	}
}

func TestConcurrentDiscovers(t *testing.T) {
	home := t.TempDir()
	for i := 0; i < 20; i++ {
		writeDoc(t, filepath.Join(home, "kb", "doc"+strings.Repeat("a", i%5+1)+string(rune('a'+i))+".md"), "# Doc\nconcurrent test content\n")
	}
	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	ctx := context.Background()

	idx1, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx1.Close()
	idx2, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, h := range []*index.Index{idx1, idx2} {
		wg.Add(1)
		go func(handle *index.Index) {
			defer wg.Done()
			res, derr := handle.Discover(ctx, index.DiscoverOptions{})
			if derr != nil {
				errs <- derr
				return
			}
			if res.IndexedCount != 20 {
				errs <- os.ErrInvalid
			}
		}(h)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent discover error: %v", err)
	}
	_ = filepath.WalkDir(filepath.Join(home, ".sidera", "backup"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), ".sidera-tmp-") {
			t.Errorf("leftover temp file in backup: %s", p)
		}
		return nil
	})

	// Also verify two independent DB caches pointing at the same shared home collapse any
	// concurrent duplicate backup copies on the subsequent scan (F10/P1-03).
	sharedHome := t.TempDir()
	docPath := filepath.Join(sharedHome, "kb", "shared.md")
	writeDoc(t, docPath, "# Shared\nv1\n")
	cfgA := makeTestConfig(t, sharedHome, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	cfgB := makeTestConfig(t, sharedHome, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idxA, err := index.Open(ctx, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	defer idxA.Close()
	idxB, err := index.Open(ctx, cfgB)
	if err != nil {
		t.Fatal(err)
	}
	defer idxB.Close()
	var wg2 sync.WaitGroup
	for _, h := range []*index.Index{idxA, idxB} {
		wg2.Add(1)
		go func(handle *index.Index) {
			defer wg2.Done()
			_, _ = handle.Discover(ctx, index.DiscoverOptions{})
		}(h)
	}
	wg2.Wait()
	// Edit to v2 and discover -> triggers pruneDir which collapses any concurrent v1 duplicates.
	writeDoc(t, docPath, "# Shared\nv2\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docPath, future, future)
	if _, err := idxA.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	hist, err := idxA.History(ctx, "kb:shared.md", "")
	if err != nil || len(hist.Entries) != 2 {
		t.Fatalf("expected exactly 2 deduplicated versions (v2, v1), got %d: %+v err=%v", len(hist.Entries), hist.Entries, err)
	}
}

func TestInterleavedIndependentDBWritersNoLostCopies(t *testing.T) {
	// Port of /tmp/sidera-verify/r_h3.sh & r_h2.sh: 3 scanners with INDEPENDENT DBs
	// sharing ONE home/backup store, keep=2, 20 files, 6 rounds.
	ctx := context.Background()
	home := t.TempDir()
	const numScanners, numFiles, numRounds, keep = 3, 20, 6, 2

	scanners := make([]*index.Index, numScanners)
	for s := 0; s < numScanners; s++ {
		cfg := makeTestConfig(t, home, config.RootConfig{ID: "docs", Path: "docs", DefaultRole: "reference"})
		cfg.Backup.Keep = keep
		idx, err := index.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()
		scanners[s] = idx
	}

	for r := 1; r <= numRounds; r++ {
		for f := 1; f <= numFiles; f++ {
			p := filepath.Join(home, "docs", fmt.Sprintf("f%02d.md", f))
			writeDoc(t, p, fmt.Sprintf("# File %d\nround %d payload\n", f, r))
		}

		var wg sync.WaitGroup
		errs := make(chan error, numScanners)
		for _, sc := range scanners {
			wg.Add(1)
			go func(h *index.Index) {
				defer wg.Done()
				res, err := h.Discover(ctx, index.DiscoverOptions{})
				if err != nil {
					errs <- err
					return
				}
				if res.BackupFailures > 0 {
					errs <- fmt.Errorf("unexpected backup_failures=%d warnings=%v", res.BackupFailures, res.Warnings)
				}
			}(sc)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d concurrent discover error: %v", r, err)
		}

		for f := 1; f <= numFiles; f++ {
			target := fmt.Sprintf("docs:f%02d.md", f)
			h, err := scanners[0].History(ctx, target, "")
			if err != nil {
				t.Fatalf("round %d history %s: %v", r, target, err)
			}
			wantCnt := min(r, keep)
			if len(h.Entries) != wantCnt {
				t.Fatalf("round %d %s: got %d copies want %d: %+v", r, target, len(h.Entries), wantCnt, h.Entries)
			}
			cur, err := scanners[0].History(ctx, target, "1")
			wantCur := fmt.Sprintf("# File %d\nround %d payload\n", f, r)
			if err != nil || cur.Content != wantCur {
				t.Fatalf("round %d %s newest=%q want %q (err=%v)", r, target, cur.Content, wantCur, err)
			}
			if r >= 2 {
				prev, err := scanners[0].History(ctx, target, "2")
				wantPrev := fmt.Sprintf("# File %d\nround %d payload\n", f, r-1)
				if err != nil || prev.Content != wantPrev {
					t.Fatalf("round %d %s prev=%q want %q (err=%v)", r, target, prev.Content, wantPrev, err)
				}
			}
		}
	}
	_ = filepath.WalkDir(filepath.Join(home, ".sidera", "backup"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), ".sidera-tmp-") {
			t.Errorf("leftover temp file in backup: %s", p)
		}
		return nil
	})
}

func TestSameSizePreservedMtimeEditIndexedAndBackedUp(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "same.md")
	writeDoc(t, docPath, "alpha_same_size_token\n")
	fi0, err := os.Stat(docPath)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := fi0.ModTime()

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Case 1: Immediate same-size edit with restored mtime (inside racy window, N5/P1-07).
	writeDoc(t, docPath, "bravo_same_size_token\n")
	if err := os.Chtimes(docPath, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	if r, err := idx.Recall(ctx, index.RecallRequest{Query: "bravo_same_size_token"}); err != nil || len(r.Targets) != 1 {
		t.Fatalf("immediate same-size preserved-mtime edit missed by index: %+v err=%v", r, err)
	}
	if h, err := idx.History(ctx, "kb:same.md", ""); err != nil || len(h.Entries) != 2 {
		t.Fatalf("immediate same-size preserved-mtime edit missed by backup: %+v err=%v", h.Entries, err)
	}

	// Case 2: Sleep past racy window (65ms), refresh stat cache, then do another same-size edit + Chtimes (caught via ctime_ns!).
	time.Sleep(65 * time.Millisecond)
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	writeDoc(t, docPath, "delta_same_size_token\n")
	if err := os.Chtimes(docPath, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	if r, err := idx.Recall(ctx, index.RecallRequest{Query: "delta_same_size_token"}); err != nil || len(r.Targets) != 1 {
		t.Fatalf("post-racy same-size preserved-mtime edit missed by index: %+v err=%v", r, err)
	}
	h3, err := idx.History(ctx, "kb:same.md", "1")
	if err != nil || h3.Content != "delta_same_size_token\n" {
		t.Fatalf("post-racy same-size edit missed by backup: got=%q err=%v", h3.Content, err)
	}
}

func TestFailedBackupCaptureRetriedOnNextScan(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0555")
	}
	ctx := context.Background()
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "retry.md")
	writeDoc(t, docPath, "# Retry\nv1 initial\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Edit to v2, freeze target backup subdir so capture fails (N2).
	writeDoc(t, docPath, "# Retry\nv2 important edit\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docPath, future, future)
	subDir := filepath.Join(home, ".sidera", "backup", "kb", "retry.md")
	if err := os.Chmod(subDir, 0o555); err != nil {
		t.Fatal(err)
	}
	resFail, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || resFail.BackupFailures != 1 || resFail.Status != "partial" {
		_ = os.Chmod(subDir, 0o755)
		t.Fatalf("expected 1 backup failure + partial status, got %+v err=%v", resFail, err)
	}

	// Restore permissions and rescan WITHOUT touching retry.md -> MUST retry and capture v2!
	if err := os.Chmod(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resRetry, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || resRetry.Status != "ok" || resRetry.BackupsCaptured != 1 {
		t.Fatalf("expected backup retry to capture v2, got %+v err=%v", resRetry, err)
	}
	cur, err := idx.History(ctx, "kb:retry.md", "1")
	if err != nil || !strings.Contains(cur.Content, "v2 important edit") {
		t.Fatalf("newest backup after retry unexpected: %q err=%v", cur.Content, err)
	}
}

func TestIncrementalEqualsRebuildStickyCanonicalAndRootRemovalInlinks(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "inc.db")

	// N3: spec-master.md + spec-v1.md -> delete spec-v1.md -> incremental canonical_status must return to "active".
	// N7: root b links to a:target.md -> remove root b -> a:target.md inlink_count must drop to 0.
	writeDoc(t, filepath.Join(home, "a", "spec-master.md"), "# Spec Master\nprimary doc\n")
	writeDoc(t, filepath.Join(home, "a", "spec-v1.md"), "# Spec v1\nolder doc\n")
	writeDoc(t, filepath.Join(home, "a", "target-doc.md"), "# Target Doc\nreferenced across roots\n")
	writeDoc(t, filepath.Join(home, "b", "linker.md"), "# Linker\nMentions target-doc.md.\n")

	openCfg := func(roots ...config.RootConfig) *index.Index {
		cfg := config.Default()
		cfg.Home = home
		cfg.Database = dbPath
		cfg.Roots = roots
		cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 0, Disabled: true, AutoScan: 0}
		idx, err := index.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return idx
	}

	rootA := config.RootConfig{ID: "a", Path: "a", DefaultRole: "reference"}
	rootB := config.RootConfig{ID: "b", Path: "b", DefaultRole: "reference"}
	idx := openCfg(rootA, rootB)
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	targetByKey := func(h *index.Index, key string) index.Target {
		cat, err := h.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, tgt := range cat.Targets {
			if tgt.TargetKey == key {
				return tgt
			}
		}
		t.Fatalf("target %q not found", key)
		return index.Target{}
	}

	if got := targetByKey(idx, "a:spec-master.md").CanonicalStatus; got != "canonical" {
		t.Fatalf("expected heuristic canonical with sibling present, got %q", got)
	}
	if got := targetByKey(idx, "a:target-doc.md").InlinkCount; got != 1 {
		t.Fatalf("expected inlink_count=1 from root b, got %d", got)
	}

	// Delete spec-v1.md -> incremental Discover must reset spec-master.md back to "active" (N3).
	if err := os.Remove(filepath.Join(home, "a", "spec-v1.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	incStatus := targetByKey(idx, "a:spec-master.md").CanonicalStatus
	if incStatus != "active" {
		t.Fatalf("sticky heuristic canonical: incremental got %q want active", incStatus)
	}
	_ = idx.Close()

	// Remove root b, reopen, and run incremental Discover -> target-doc.md inlink_count must drop to 0 without --rebuild (N7, A2).
	idx2 := openCfg(rootA)
	defer idx2.Close()
	if _, err := idx2.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := targetByKey(idx2, "a:target-doc.md").InlinkCount; got != 0 {
		t.Fatalf("after root b removal, target-doc.md kept stale inlink_count=%d (want 0)", got)
	}
	// Verify incremental still matches --rebuild identically!
	if _, err := idx2.Discover(ctx, index.DiscoverOptions{Rebuild: true}); err != nil {
		t.Fatal(err)
	}
	if got := targetByKey(idx2, "a:spec-master.md").CanonicalStatus; got != incStatus {
		t.Fatalf("incremental (%q) != rebuild (%q)", incStatus, got)
	}
	if got := targetByKey(idx2, "a:target-doc.md").InlinkCount; got != 0 {
		t.Fatalf("rebuild inlink_count=%d want 0", got)
	}
}

func TestNoOpScanZeroBackupWrites(t *testing.T) {
	// Verifies N8: an unchanged rescan writes ZERO temp files and leaves all backup
	// directory mtimes and copy file mtimes/inodes untouched (including backup-only
	// non-indexed files and depth > 5 files!).
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "indexed.md"), "# Indexed\nbody\n")
	writeDoc(t, filepath.Join(home, "kb", "scripts", "tool.sh"), "#!/bin/sh\necho ok\n")
	writeDoc(t, filepath.Join(home, "kb", "a", "b", "c", "d", "e", "f", "deep.md"), "# Deep\nbody\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	res1, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || res1.BackupsCaptured != 3 {
		t.Fatalf("initial discover: res=%+v err=%v", res1, err)
	}

	type snapEntry struct {
		mtimeNs int64
		inode   uint64
		size    int64
	}
	snapshotBackupTree := func() map[string]snapEntry {
		m := make(map[string]snapEntry)
		root := filepath.Join(home, ".sidera", "backup")
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			st := fsutil.StatIdentity(fi)
			m[p] = snapEntry{mtimeNs: st.MtimeNs, inode: st.Inode, size: st.Size}
			return nil
		})
		return m
	}

	before := snapshotBackupTree()
	time.Sleep(25 * time.Millisecond)

	res2, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || res2.BackupsCaptured != 0 || res2.BackupFailures != 0 {
		t.Fatalf("no-op discover unexpected: res=%+v err=%v", res2, err)
	}
	after := snapshotBackupTree()

	if len(before) != len(after) {
		t.Fatalf("backup tree entry count changed on no-op scan: before=%d after=%d", len(before), len(after))
	}
	for p, bSnap := range before {
		aSnap, ok := after[p]
		if !ok {
			t.Fatalf("path %q disappeared on no-op scan", p)
		}
		if aSnap != bSnap {
			t.Fatalf("backup entry %q was modified on no-op scan: before=%+v after=%+v", p, bSnap, aSnap)
		}
	}
}
