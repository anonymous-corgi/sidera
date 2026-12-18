package index_test

import (
	"context"
	"database/sql"
	"encoding/json"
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
	if err != nil || doc.SchemaVersion != 604 || !doc.FTS5Ready || !doc.TrigramReady || !doc.IntegrityOK || !doc.BackupWritable {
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
	if hDeep, err := idx.History(ctx, filepath.Join(home, "kb", "a", "b", "c", "d", "e", "f", "deep.md"), ""); err != nil || len(hDeep.Entries) != 1 {
		t.Fatalf("deep file should be backed up: entries=%+v err=%v", hDeep.Entries, err)
	}
	if hSh, err := idx.History(ctx, filepath.Join(home, "kb", "scripts", "tool.sh"), ""); err != nil || len(hSh.Entries) != 1 {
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
			t.Fatalf("unchanged target %s had updated_at=%s want %s", tgt.Path, tgt.UpdatedAt, t1.Format(time.RFC3339))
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
	byPath := map[string]index.Target{}
	for _, tgt := range cat2.Targets {
		byPath[tgt.Path] = tgt
	}
	if byPath[docA].UpdatedAt != t1.Format(time.RFC3339) {
		t.Fatalf("unchanged a.md updated_at changed to %s", byPath[docA].UpdatedAt)
	}
	if byPath[docB].UpdatedAt != curTime.Format(time.RFC3339) {
		t.Fatalf("edited b.md updated_at=%s want %s", byPath[docB].UpdatedAt, curTime.Format(time.RFC3339))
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
		if tgt.Path == docA && tgt.Role != "rule" {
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
	byPath := map[string]index.Target{}
	for _, tgt := range cat.Targets {
		byPath[tgt.Path] = tgt
	}
	if byPath[filepath.Join(home, "kb", "runbooks", "oncall.md")].Role != "rule" {
		t.Fatalf("first-match role_rule failed: %+v", byPath[filepath.Join(home, "kb", "runbooks", "oncall.md")])
	}
	inv := byPath[filepath.Join(home, "kb", "facts", "inventory.md")]
	if inv.Role != "knowledge" || inv.KnowledgeKind != "fact_sheet" || inv.Volatility != "stateful" {
		t.Fatalf("facts role_rule failed: %+v", inv)
	}
	ov := byPath[filepath.Join(home, "kb", "facts", "override.md")]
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
	byPath := map[string]index.Target{}
	for _, tgt := range cat.Targets {
		byPath[tgt.Path] = tgt
	}
	skillPath := filepath.Join(home, "kb", "skills", "deploy", "SKILL.md")
	canaryPath := filepath.Join(home, "kb", "skills", "deploy", "refs", "canary.md")
	readmePath := filepath.Join(home, "kb", "docs", "README.md")
	invPath := filepath.Join(home, "kb", "docs", "hosts-inventory.md")
	polV1Path := filepath.Join(home, "kb", "docs", "policy-v1.md")
	polV2Path := filepath.Join(home, "kb", "docs", "policy-v2.md")
	skill := byPath[skillPath]
	if skill.Role != "skill" || skill.Title != "deploy_tool" || skill.CanonicalStatus != "canonical" || skill.AuthorityWeight != 1.5 {
		t.Fatalf("unexpected SKILL.md target: %+v", skill)
	}
	sub := byPath[canaryPath]
	if sub.ParentSkillPath != skillPath {
		t.Fatalf("subasset parent_skill_path=%q want %q", sub.ParentSkillPath, skillPath)
	}
	if byPath[readmePath].Role != "knowledge" {
		t.Fatalf("README.md role=%q want knowledge", byPath[readmePath].Role)
	}
	inv := byPath[invPath]
	if inv.KnowledgeKind != "fact_sheet" || inv.Volatility != "stateful" || inv.InlinkCount < 2 {
		t.Fatalf("hosts-inventory metadata/inlinks unexpected: %+v", inv)
	}
	if byPath[polV1Path].CanonicalStatus != "superseded_heuristic" || byPath[polV1Path].SupersededBy != polV2Path {
		t.Fatalf("version family heuristic unexpected: %+v", byPath[polV1Path])
	}

	rSub, err := idx.Recall(ctx, index.RecallRequest{Query: "zebra_canary_step", Explain: true})
	if err != nil || len(rSub.Targets) == 0 || rSub.Targets[0].Path != skillPath {
		t.Fatalf("subasset collapse failed: %+v err=%v", rSub.Targets, err)
	}
	if len(rSub.Targets[0].MatchedSubassets) != 1 || rSub.Targets[0].MatchedSubassets[0] != canaryPath || rSub.Targets[0].ScoreBreakdown == nil || !rSub.Targets[0].ScoreBreakdown.LiftedFromSubasset {
		t.Fatalf("expected lifted subasset explain with abs path: %+v", rSub.Targets[0])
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

	r1Coffee := filepath.Join(home, "r1", "coffee.md")
	r1Lock := filepath.Join(home, "r1", "lock.md")
	r2Deploy := filepath.Join(home, "r2", "deploy.md")
	en, err := idx.Recall(ctx, index.RecallRequest{Query: "rollout procedure", Explain: true})
	if err != nil || len(en.Targets) == 0 || en.Targets[0].Path != r2Deploy || en.Targets[0].ScoreBreakdown == nil || en.Targets[0].ScoreBreakdown.FinalScore <= 0 {
		t.Fatalf("English recall/explain failed: %+v err=%v", en, err)
	}
	cjk, err := idx.Recall(ctx, index.RecallRequest{Query: "咖啡豆的偏好"})
	if err != nil || len(cjk.Targets) == 0 || cjk.Targets[0].Path != r1Coffee {
		t.Fatalf("CJK recall failed: %+v err=%v", cjk, err)
	}
	shortCJK, err := idx.Recall(ctx, index.RecallRequest{Query: "锁"})
	if err != nil || len(shortCJK.Targets) == 0 || shortCJK.Targets[0].Path != r1Lock {
		t.Fatalf("short CJK recall failed: %+v err=%v", shortCJK, err)
	}
	byPath, err := idx.Recall(ctx, index.RecallRequest{Query: "r2:deploy.md"})
	if err != nil || len(byPath.Targets) == 0 || byPath.Targets[0].Path != r2Deploy {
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
	if err != nil || len(byTag.Targets) != 1 || byTag.Targets[0].Path != r1Coffee {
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
	if err != nil || implied.View != "targets" || len(implied.Targets) != 1 || implied.Targets[0].Path != newFile {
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
	hist, err := idxA.History(ctx, docPath, "")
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
			target := filepath.Join(home, "docs", fmt.Sprintf("f%02d.md", f))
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
	if h, err := idx.History(ctx, docPath, ""); err != nil || len(h.Entries) != 2 {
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
	h3, err := idx.History(ctx, docPath, "1")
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
	cur, err := idx.History(ctx, docPath, "1")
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

	targetByPath := func(h *index.Index, p string) index.Target {
		cat, err := h.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, tgt := range cat.Targets {
			if tgt.Path == p {
				return tgt
			}
		}
		t.Fatalf("target %q not found", p)
		return index.Target{}
	}
	specMaster := filepath.Join(home, "a", "spec-master.md")
	targetDoc := filepath.Join(home, "a", "target-doc.md")

	if got := targetByPath(idx, specMaster).CanonicalStatus; got != "canonical" {
		t.Fatalf("expected heuristic canonical with sibling present, got %q", got)
	}
	if got := targetByPath(idx, targetDoc).InlinkCount; got != 1 {
		t.Fatalf("expected inlink_count=1 from root b, got %d", got)
	}

	// Delete spec-v1.md -> incremental Discover must reset spec-master.md back to "active" (N3).
	if err := os.Remove(filepath.Join(home, "a", "spec-v1.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	incStatus := targetByPath(idx, specMaster).CanonicalStatus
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
	if got := targetByPath(idx2, targetDoc).InlinkCount; got != 0 {
		t.Fatalf("after root b removal, target-doc.md kept stale inlink_count=%d (want 0)", got)
	}
	// Verify incremental still matches --rebuild identically!
	if _, err := idx2.Discover(ctx, index.DiscoverOptions{Rebuild: true}); err != nil {
		t.Fatal(err)
	}
	if got := targetByPath(idx2, specMaster).CanonicalStatus; got != incStatus {
		t.Fatalf("incremental (%q) != rebuild (%q)", incStatus, got)
	}
	if got := targetByPath(idx2, targetDoc).InlinkCount; got != 0 {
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

// TestSymlinkedHomeTransientErrorPreservesTargetsAndBackupDir is the regression test for v0.6.2 Bug 1
// (opus-bon P1-1, gemini P0-1).
func TestSymlinkedHomeTransientErrorPreservesTargetsAndBackupDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 000")
	}
	ctx := context.Background()
	outer := t.TempDir()
	realParent := filepath.Join(outer, "real")
	realHome := filepath.Join(realParent, "korgi")
	symHome := filepath.Join(outer, "home")
	writeDoc(t, filepath.Join(realHome, "kb", "a.md"), "# Doc A\nsymlink_probe_alpha\n")
	writeDoc(t, filepath.Join(realHome, "kb", "scripts", "run.sh"), "#!/bin/sh\necho hi\n")
	if err := os.Symlink(realHome, symHome); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "sym.db")
	cfg := config.Default()
	cfg.Home = symHome
	cfg.Database = dbPath
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "kb", DefaultRole: "knowledge"}}
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576, AutoScan: 0}

	// 1. Gemini P0-1: first discover with non-existent .sidera/backup under symlinked home must succeed!
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	res, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil {
		_ = idx.Close()
		t.Fatalf("initial Discover: %v", err)
	}
	if res.BackupFailures != 0 || res.BackupsCaptured != 2 || res.Status != "ok" {
		_ = idx.Close()
		t.Fatalf("symlinked home first backup failed (gemini P0-1): %+v", res)
	}
	_ = idx.Close()

	// 2. Opus P1-1: transient FS error (chmod 000 realParent) must NEVER wipe targets or rewrite abs_path!
	if err := os.Chmod(realParent, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(realParent, 0o755) }()

	idxOutage, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open during transient outage failed: %v", err)
	}
	rec, err := idxOutage.Recall(ctx, index.RecallRequest{Query: "symlink_probe_alpha"})
	if err != nil || len(rec.Targets) != 1 {
		_ = idxOutage.Close()
		t.Fatalf("targets wiped during transient FS outage: len=%d err=%v", len(rec.Targets), err)
	}
	raw, _ := sql.Open("sqlite", dbPath)
	var gotAbs string
	_ = raw.QueryRow(`SELECT abs_path FROM knowledge_roots WHERE root_id = 'kb'`).Scan(&gotAbs)
	_ = raw.Close()
	wantAbs, _ := filepath.EvalSymlinks(filepath.Join(realHome, "kb"))
	// Restore permissions before checking wantAbs if needed:
	_ = os.Chmod(realParent, 0o755)
	if wantAbs == "" {
		wantAbs, _ = filepath.EvalSymlinks(filepath.Join(realHome, "kb"))
	}
	if gotAbs != wantAbs {
		_ = idxOutage.Close()
		t.Fatalf("transient FS outage rewrote abs_path to %q, want %q", gotAbs, wantAbs)
	}
	_ = idxOutage.Close()

	// 3. Root-level ReadDir failure (chmod 0111 kb dir): Stat succeeds, ReadDir fails -> must preserve backup_state & targets!
	kbDir := filepath.Join(realHome, "kb")
	if err := os.Chmod(kbDir, 0o111); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(kbDir, 0o755) }()

	idxRD, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open before ReadDir error: %v", err)
	}
	defer idxRD.Close()
	if _, err := idxRD.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatalf("Discover with root ReadDir error failed: %v", err)
	}
	raw2, _ := sql.Open("sqlite", dbPath)
	var tgtCnt, bkpCnt int
	_ = raw2.QueryRow(`SELECT count(*) FROM knowledge_targets WHERE root_id = 'kb'`).Scan(&tgtCnt)
	_ = raw2.QueryRow(`SELECT count(*) FROM backup_state WHERE root_id = 'kb'`).Scan(&bkpCnt)
	_ = raw2.Close()
	if tgtCnt != 1 || bkpCnt != 1 {
		t.Fatalf("root ReadDir failure dropped rows: targets=%d (want 1) backup_state=%d (want 1)", tgtCnt, bkpCnt)
	}
}

// TestHistoryShowPreviousMatchesRestorePrevious is the regression test for v0.6.2 Bug 2b (opus P1-3).
func TestHistoryShowPreviousMatchesRestorePrevious(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	docPath := filepath.Join(home, "kb", "doc.md")
	writeDoc(t, docPath, "v1\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Single backup v1 + uncaptured edit v2 on disk: BOTH history --show previous and restore previous must choose v1!
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	writeDoc(t, docPath, "v2\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(docPath, future, future)

	show1, err := idx.History(ctx, docPath, "previous")
	if err != nil || show1.Content != "v1\n" {
		t.Fatalf("single-backup history --show previous got %q err=%v, want v1", show1.Content, err)
	}

	// Capture v2, then make uncaptured edit v3 on disk: BOTH must pick v2!
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	writeDoc(t, docPath, "v3\n")
	show2, err := idx.History(ctx, docPath, "previous")
	if err != nil {
		t.Fatalf("history --show previous with uncaptured v3: %v", err)
	}
	if _, err := idx.Restore(ctx, docPath, "previous"); err != nil {
		t.Fatalf("restore previous with uncaptured v3: %v", err)
	}
	restored, _ := os.ReadFile(docPath)
	if show2.Content != string(restored) || string(restored) != "v2\n" {
		t.Fatalf("history --show previous (%q) != restore previous (%q), want v2", show2.Content, string(restored))
	}

	// Corrupt v2 copy on disk while live file is v3 -> BOTH history --show previous and restore previous
	// must skip corrupt v2 with a warning and select intact v1!
	writeDoc(t, docPath, "v3\n")
	hist, err := idx.History(ctx, docPath, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range hist.Entries {
		b, _ := os.ReadFile(e.Path)
		if string(b) == "v2\n" {
			_ = os.WriteFile(e.Path, []byte("torn-v2"), 0o644)
		}
	}
	showCorrupt, err := idx.History(ctx, docPath, "previous")
	if err != nil || showCorrupt.Content != "v1\n" || len(showCorrupt.Warnings) == 0 {
		t.Fatalf("history --show previous must skip corrupt copy with warning: got content=%q warns=%v err=%v", showCorrupt.Content, showCorrupt.Warnings, err)
	}
	resCorrupt, err := idx.Restore(ctx, docPath, "previous")
	if err != nil || len(resCorrupt.Warnings) == 0 {
		t.Fatalf("restore previous must skip corrupt copy with warning: res=%+v err=%v", resCorrupt, err)
	}
	if got, _ := os.ReadFile(docPath); string(got) != "v1\n" {
		t.Fatalf("restore after skipping corrupt v2 got %q want v1", got)
	}
}

// TestNewerSchemaRefusedNotDropped is the regression test for v0.6.2 Bug 3b (fable P1-2, opus P2-1).
func TestNewerSchemaRefusedNotDropped(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "a.md"), "# A\nkeep me\n")
	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()

	raw, err := sql.Open("sqlite", cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 999;`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	if _, err := index.Open(ctx, cfg); err == nil || !strings.Contains(strings.ToLower(err.Error()), "newer") {
		t.Fatalf("Open must refuse newer schema version, got err=%v", err)
	}
	if _, err := index.OpenForRebuild(ctx, cfg); err == nil || !strings.Contains(strings.ToLower(err.Error()), "newer") {
		t.Fatalf("OpenForRebuild must refuse newer schema version, got err=%v", err)
	}
	raw2, _ := sql.Open("sqlite", cfg.Database)
	var uv, cnt int
	_ = raw2.QueryRow(`PRAGMA user_version`).Scan(&uv)
	_ = raw2.QueryRow(`SELECT count(*) FROM knowledge_targets`).Scan(&cnt)
	_ = raw2.Close()
	if uv != 999 || cnt != 1 {
		t.Fatalf("newer DB was mutated/dropped: user_version=%d (want 999) targets=%d (want 1)", uv, cnt)
	}
}

// TestQuickCheckSkippedOnOpenButRunsInDoctorAndRebuild is the regression test for v0.6.2 Bug 5.
func TestQuickCheckSkippedOnOpenButRunsInDoctorAndRebuild(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "a.md"), "# A\nalpha_qc_probe\n")
	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})

	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()

	// Checkpoint WAL and corrupt the B-tree page header of knowledge_links (a non-page-1 table)
	// so PRAGMA quick_check fails while metadata/roots/targets remain readable.
	raw, err := sql.Open("sqlite", cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = raw.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)
	var rootPage, pageSize int
	if err := raw.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name = 'knowledge_links'`).Scan(&rootPage); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	if rootPage <= 1 {
		t.Fatalf("expected knowledge_links rootpage > 1, got %d", rootPage)
	}
	dbBytes, err := os.ReadFile(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	dbBytes[(rootPage-1)*pageSize] = 0xff // invalid B-tree page type
	if err := os.WriteFile(cfg.Database, dbBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Normal Open and OpenReadOnly must NOT run PRAGMA quick_check and must succeed!
	idx2, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("normal Open must skip PRAGMA quick_check, got err=%v", err)
	}
	// Doctor MUST run PRAGMA quick_check and report IntegrityOK == false!
	doc, err := idx2.Doctor(ctx)
	if err != nil {
		_ = idx2.Close()
		t.Fatalf("Doctor failed: %v", err)
	}
	if doc.IntegrityOK {
		_ = idx2.Close()
		t.Fatalf("Doctor must run PRAGMA quick_check and detect corruption, got IntegrityOK=true")
	}
	_ = idx2.Close()

	idxRO, err := index.OpenReadOnly(ctx, cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly must skip PRAGMA quick_check, got err=%v", err)
	}
	_ = idxRO.Close()

	// OpenForRebuild MUST run PRAGMA quick_check and detect the page corruption (failing in-place drop without unlinking).
	fiBefore, _ := os.Stat(cfg.Database)
	if _, err := index.OpenForRebuild(ctx, cfg); err == nil {
		t.Fatal("OpenForRebuild must run PRAGMA quick_check and detect page corruption")
	}
	fiAfter, err := os.Stat(cfg.Database)
	if err != nil || fsutil.StatIdentity(fiAfter).Inode != fsutil.StatIdentity(fiBefore).Inode {
		t.Fatalf("OpenForRebuild must never unlink DB on page corruption: err=%v", err)
	}

	// On a recoverable broken cache (dropped table), OpenForRebuild + Discover(Rebuild: true) rebuilds cleanly and passes quick_check.
	cfg2 := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idxClean, err := index.Open(ctx, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idxClean.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = idxClean.Close()
	rawDrop, _ := sql.Open("sqlite", cfg2.Database)
	_, _ = rawDrop.Exec(`DROP TABLE targets_fts;`)
	_ = rawDrop.Close()
	idxReb, err := index.OpenForRebuild(ctx, cfg2)
	if err != nil {
		t.Fatalf("OpenForRebuild on recoverable broken cache failed: %v", err)
	}
	defer idxReb.Close()
	if _, err := idxReb.Discover(ctx, index.DiscoverOptions{Rebuild: true}); err != nil {
		t.Fatalf("Discover --rebuild failed: %v", err)
	}
	docAfter, err := idxReb.Doctor(ctx)
	if err != nil || !docAfter.IntegrityOK {
		t.Fatalf("Doctor after rebuild must report IntegrityOK=true, got %+v err=%v", docAfter, err)
	}
}

// TestAbsolutePathsOnlyAndTargetResolution verifies Decision-2 / Decision-4:
// all recall/catalog JSON outputs use absolute paths without target_key/rel_path/root:rel;
// history/restore accept absolute paths (including through symlinked roots), reject legacy root:rel
// with an actionable hint, reject out-of-root paths, and refuse restoring over leaf symlinks.
func TestAbsolutePathsOnlyAndTargetResolution(t *testing.T) {
	ctx := context.Background()
	outer := t.TempDir()
	realHome := filepath.Join(outer, "real-home")
	symHome := filepath.Join(outer, "sym-home")
	writeDoc(t, filepath.Join(realHome, "kb", "skills", "s1", "SKILL.md"), "# Skill One\nskill body\n")
	writeDoc(t, filepath.Join(realHome, "kb", "skills", "s1", "ref.md"), "# Sub Asset\nsubasset_abs_probe\n")
	writeDoc(t, filepath.Join(realHome, "kb", "docs", "policy-v1.md"), "# Policy v1\nold\n")
	writeDoc(t, filepath.Join(realHome, "kb", "docs", "policy-v2.md"), "# Policy v2\nnew\n")
	writeDoc(t, filepath.Join(realHome, "kb", "real.md"), "important real content\n")
	if err := os.Symlink(realHome, symHome); err != nil {
		t.Fatal(err)
	}

	cfg := makeTestConfig(t, symHome, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	assertNoLegacyFields := func(label string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for _, forbidden := range []string{`"target_key"`, `"rel_path"`, `"kb:`} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("%s JSON leaked forbidden %s:\n%s", label, forbidden, s)
			}
		}
	}

	rec, err := idx.Recall(ctx, index.RecallRequest{Query: "subasset_abs_probe"})
	if err != nil || len(rec.Targets) != 1 || !filepath.IsAbs(rec.Targets[0].Path) || rec.Targets[0].RootID != "kb" {
		t.Fatalf("recall unexpected: %+v err=%v", rec, err)
	}
	assertNoLegacyFields("recall", rec)

	for _, view := range []string{"l0", "index", "roots", "targets"} {
		cat, err := idx.Catalog(ctx, index.CatalogRequest{View: view})
		if err != nil {
			t.Fatalf("catalog %s: %v", view, err)
		}
		assertNoLegacyFields("catalog-"+view, cat)
	}

	// History accepts both symlinked and resolved absolute paths.
	symDoc := filepath.Join(symHome, "kb", "docs", "policy-v1.md")
	realDoc, _ := filepath.EvalSymlinks(filepath.Join(realHome, "kb", "docs", "policy-v1.md"))
	hSym, err := idx.History(ctx, symDoc, "")
	if err != nil || len(hSym.Entries) != 1 || hSym.Path != realDoc || hSym.RootID != "kb" {
		t.Fatalf("history via symlinked path failed: %+v err=%v", hSym, err)
	}
	assertNoLegacyFields("history", hSym)

	// Legacy root:rel rejected with clear hint to pass absolute path.
	if _, err := idx.History(ctx, "kb:docs/policy-v1.md", ""); !errors.Is(err, index.ErrInvalidInput) || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("expected ErrInvalidInput with absolute-path hint for root:rel, got %v", err)
	}
	if _, err := idx.Restore(ctx, "kb:docs/policy-v1.md", ""); !errors.Is(err, index.ErrInvalidInput) || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("expected ErrInvalidInput with absolute-path hint for restore root:rel, got %v", err)
	}
	// Paths outside every configured root rejected.
	if _, err := idx.History(ctx, filepath.Join(outer, "outside.md"), ""); !errors.Is(err, index.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for out-of-root path, got %v", err)
	}

	// Replacing a backed-up file with an in-root symlink: history still works, restore refuses without touching referent!
	targetFile := filepath.Join(realHome, "kb", "docs", "policy-v1.md")
	realRef := filepath.Join(realHome, "kb", "real.md")
	if err := os.Remove(targetFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRef, targetFile); err != nil {
		t.Fatal(err)
	}
	if h, err := idx.History(ctx, targetFile, ""); err != nil || len(h.Entries) != 1 {
		t.Fatalf("history on symlink-replaced file should still list backups: %+v err=%v", h, err)
	}
	if _, err := idx.Restore(ctx, targetFile, "1"); !errors.Is(err, index.ErrInvalidInput) {
		t.Fatalf("restore over leaf symlink must refuse with ErrInvalidInput, got %v", err)
	}
	if got, _ := os.ReadFile(realRef); string(got) != "important real content\n" {
		t.Fatalf("restore over leaf symlink overwrote referent: got %q", got)
	}
}

// TestRestoreRejectsObsoleteAndRetargetedRoots is the regression test for P0-1:
// restore/write resolution uses ONLY current resolved configured roots and never authorizes
// writes via a DB-cached root path (both after config path change and symlink retarget).
func TestRestoreRejectsObsoleteAndRetargetedRoots(t *testing.T) {
	ctx := context.Background()

	// 1. Config path changed from old -> new without re-discovering.
	t.Run("config_path_moved", func(t *testing.T) {
		home := t.TempDir()
		oldDir := filepath.Join(home, "old")
		newDir := filepath.Join(home, "new")
		oldFile := filepath.Join(oldDir, "t.md")
		writeDoc(t, oldFile, "# T\nv1 original\n")
		_ = os.MkdirAll(newDir, 0o755)

		cfgOld := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "old", DefaultRole: "knowledge"})
		idxOld, err := index.Open(ctx, cfgOld)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := idxOld.Discover(ctx, index.DiscoverOptions{}); err != nil {
			idxOld.Close()
			t.Fatal(err)
		}
		idxOld.Close()

		// Edit old/t.md and move config to kb -> new without running discover.
		writeDoc(t, oldFile, "# T\nv2 out-of-root live bytes\n")
		cfgNew := cfgOld
		cfgNew.Roots = []config.RootConfig{{ID: "kb", Path: "new", DefaultRole: "knowledge"}}

		// Neither OpenReadOnly+Restore nor RestoreFromConfig may authorize writing to old/t.md!
		roIdx, err := index.OpenReadOnly(ctx, cfgNew)
		if err != nil {
			t.Fatalf("OpenReadOnly: %v", err)
		}
		defer roIdx.Close()
		if _, err := roIdx.Restore(ctx, oldFile, "1"); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("roIdx.Restore on obsolete DB-cached root must fail with ErrInvalidInput, got %v", err)
		}
		if _, err := index.RestoreFromConfig(ctx, cfgNew, oldFile, "1"); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("RestoreFromConfig on obsolete root must fail with ErrInvalidInput, got %v", err)
		}
		if got, _ := os.ReadFile(oldFile); string(got) != "# T\nv2 out-of-root live bytes\n" {
			t.Fatalf("P0-1: obsolete out-of-root file was overwritten! got %q", string(got))
		}
		// Read-only historical lookup via roIdx.History may still consult cached DB path.
		if hist, err := roIdx.History(ctx, oldFile, ""); err != nil || len(hist.Entries) != 1 {
			t.Fatalf("expected historical read-only history lookup to work via cached DB path: %+v err=%v", hist, err)
		}
	})

	// 2. Configured symlink root retargeted from dirA -> dirB without re-discovering.
	t.Run("configured_symlink_retargeted", func(t *testing.T) {
		home := t.TempDir()
		dirA := filepath.Join(home, "dirA")
		dirB := filepath.Join(home, "dirB")
		symRoot := filepath.Join(home, "symroot")
		fileA := filepath.Join(dirA, "t.md")
		writeDoc(t, fileA, "# A\nv1 backup\n")
		_ = os.MkdirAll(dirB, 0o755)
		if err := os.Symlink(dirA, symRoot); err != nil {
			t.Fatal(err)
		}

		cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "symroot", DefaultRole: "knowledge"})
		idx, err := index.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()
		if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
			t.Fatal(err)
		}

		// Retarget symlink symroot -> dirB and modify dirA/t.md without re-discovering.
		if err := os.Remove(symRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dirB, symRoot); err != nil {
			t.Fatal(err)
		}
		writeDoc(t, fileA, "# A\nlive bytes after retarget\n")

		if _, err := idx.Restore(ctx, fileA, "1"); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("Restore on previous symlink target dirA must fail after retarget, got %v", err)
		}
		if _, err := index.RestoreFromConfig(ctx, cfg, fileA, "1"); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("RestoreFromConfig on previous symlink target dirA must fail after retarget, got %v", err)
		}
		if got, _ := os.ReadFile(fileA); string(got) != "# A\nlive bytes after retarget\n" {
			t.Fatalf("P0-1: retargeted symlink old target file was overwritten! got %q", string(got))
		}
	})
}

// TestRejectNonNormalizedPathsAndSymlinkEscapeOnHistoryAndRestore is the regression test for P0-2:
// rejects '.', '..', '//', trailing slash on history/restore, resolves parent symlinks cleanly,
// keeps leaf-symlink refusal, and verifies both files' bytes remain intact.
func TestRejectNonNormalizedPathsAndSymlinkEscapeOnHistoryAndRestore(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	outer := t.TempDir()
	kb := filepath.Join(home, "kb")
	rootFile := filepath.Join(kb, "t.md")
	subFile := filepath.Join(kb, "a", "t.md")
	_ = os.MkdirAll(filepath.Join(kb, "a", "b"), 0o755)
	if err := os.Symlink("a/b", filepath.Join(kb, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outer, filepath.Join(kb, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(outer, "secret.md")
	writeDoc(t, secretFile, "outside secret bytes\n")

	writeDoc(t, rootFile, "root v1\n")
	writeDoc(t, subFile, "sub v1\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	writeDoc(t, rootFile, "root v2 live\n")
	writeDoc(t, subFile, "sub v2 live\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(rootFile, future, future)
	_ = os.Chtimes(subFile, future, future)
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Non-normalized inputs MUST be rejected on BOTH History and Restore (including kb/link/../t.md!).
	badPaths := []string{
		filepath.Join(kb, "link") + "/../t.md",
		kb + "//t.md",
		kb + "/./t.md",
		kb + "/t.md/",
		kb + "/..",
		kb + "/.",
		"/",
		filepath.Join(kb, "escape_dir", "secret.md"),
	}
	for _, p := range badPaths {
		if _, err := idx.History(ctx, p, ""); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("History(%q): expected ErrInvalidInput, got %v", p, err)
		}
		if _, err := idx.Restore(ctx, p, "1"); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("Restore(%q): expected ErrInvalidInput, got %v", p, err)
		}
		if _, err := index.RestoreFromConfig(ctx, cfg, p, "1"); !errors.Is(err, index.ErrInvalidInput) {
			t.Fatalf("RestoreFromConfig(%q): expected ErrInvalidInput, got %v", p, err)
		}
	}
	// Assert BOTH files' bytes remain completely untouched!
	if b, _ := os.ReadFile(rootFile); string(b) != "root v2 live\n" {
		t.Fatalf("P0-2: kb/t.md was modified: %q", string(b))
	}
	if b, _ := os.ReadFile(subFile); string(b) != "sub v2 live\n" {
		t.Fatalf("P0-2: kb/a/t.md was modified: %q", string(b))
	}

	// Leaf symlink inside root MUST be refused by Restore, leaving referent untouched.
	leafSym := filepath.Join(kb, "leaf.md")
	writeDoc(t, leafSym, "leaf v1\n")
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(leafSym)
	if err := os.Symlink(secretFile, leafSym); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Restore(ctx, leafSym, "1"); !errors.Is(err, index.ErrInvalidInput) {
		t.Fatalf("Restore over leaf symlink: expected ErrInvalidInput, got %v", err)
	}
	if b, _ := os.ReadFile(secretFile); string(b) != "outside secret bytes\n" {
		t.Fatalf("leaf symlink referent overwritten: %q", string(b))
	}
}

// TestConcurrentRecallAndCatalogNoROPoolDeadlock is the regression test for P1-1:
// 32 parallel goroutines sharing one *index.Index calling mixed Recall and Catalog views
// must never self-deadlock on the 4-connection RO SQLite pool.
func TestConcurrentRecallAndCatalogNoROPoolDeadlock(t *testing.T) {
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "skills", "deploy", "SKILL.md"), "---\ntitle: Deploy Skill\n---\n# Deploy\nRunbook for deployments\n")
	writeDoc(t, filepath.Join(home, "kb", "skills", "deploy", "rollback.md"), "# Rollback\nsubasset_probe_token checklist\n")
	writeDoc(t, filepath.Join(home, "kb", "docs", "policy-v1.md"), "---\ncanonical_status: superseded\nsuperseded_by: policy-v2.md\n---\n# Policy v1\nparallel_probe_token old\n")
	writeDoc(t, filepath.Join(home, "kb", "docs", "policy-v2.md"), "# Policy v2\nparallel_probe_token current\n")
	for i := 0; i < 16; i++ {
		writeDoc(t, filepath.Join(home, "notes", fmt.Sprintf("note-%02d.md", i)), fmt.Sprintf("# Note %d\nparallel_probe_token item %d\n", i, i))
	}

	cfg := makeTestConfig(t, home,
		config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"},
		config.RootConfig{ID: "notes", Path: "notes", DefaultRole: "reference"},
	)
	idx, err := index.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(context.Background(), index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 4; iter++ {
				switch (id + iter) % 6 {
				case 0:
					if resp, err := idx.Recall(ctx, index.RecallRequest{Query: "parallel_probe_token", IncludeSuperseded: true}); err != nil || len(resp.Targets) == 0 {
						errCh <- fmt.Errorf("g%d recall: len=%d err=%v", id, len(resp.Targets), err)
						return
					}
				case 1:
					if resp, err := idx.Recall(ctx, index.RecallRequest{Query: "subasset_probe_token"}); err != nil || len(resp.Targets) == 0 {
						errCh <- fmt.Errorf("g%d recall subasset: len=%d err=%v", id, len(resp.Targets), err)
						return
					}
				case 2:
					if _, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 20}); err != nil {
						errCh <- fmt.Errorf("g%d catalog targets: %v", id, err)
						return
					}
				case 3:
					if _, err := idx.Catalog(ctx, index.CatalogRequest{View: "l0"}); err != nil {
						errCh <- fmt.Errorf("g%d catalog l0: %v", id, err)
						return
					}
				case 4:
					if _, err := idx.Catalog(ctx, index.CatalogRequest{View: "index"}); err != nil {
						errCh <- fmt.Errorf("g%d catalog index: %v", id, err)
						return
					}
				case 5:
					if _, err := idx.Catalog(ctx, index.CatalogRequest{View: "roots"}); err != nil {
						errCh <- fmt.Errorf("g%d catalog roots: %v", id, err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// TestExactRelativeNamePreservedWithLeadingAndTrailingSpaces is the regression test for P1-3:
// filenames with leading/trailing spaces keep exact DB identity, do not collide with trimmed
// spellings, and round-trip cleanly from Catalog/Recall into History and Restore.
func TestExactRelativeNamePreservedWithLeadingAndTrailingSpaces(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	leadSpace := filepath.Join(home, "kb", " lead.md")
	plain := filepath.Join(home, "kb", "lead.md")
	tailSpace := filepath.Join(home, "kb", "tail .md")

	writeDoc(t, leadSpace, "# Lead Space\nexact_space_probe lead_v1\n")
	writeDoc(t, plain, "# Plain\nexact_space_probe plain_v1\n")
	writeDoc(t, tailSpace, "# Tail Space\nexact_space_probe tail_v1\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	catTargets, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(catTargets.Targets) != 3 {
		t.Fatalf("expected 3 distinct targets for leading/plain/trailing spellings, got %d: %+v", len(catTargets.Targets), catTargets.Targets)
	}
	seenTargets := make(map[string]bool)
	for _, tgt := range catTargets.Targets {
		seenTargets[tgt.Path] = true
	}
	for _, want := range []string{leadSpace, plain, tailSpace} {
		if !seenTargets[want] {
			t.Fatalf("missing exact target path %q in Catalog(targets): %+v", want, seenTargets)
		}
	}

	catIdx, err := idx.Catalog(ctx, index.CatalogRequest{View: "index", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	seenIdx := make(map[string]bool)
	for _, e := range catIdx.IndexEntries {
		seenIdx[e.Path] = true
	}
	for _, want := range []string{leadSpace, plain, tailSpace} {
		if !seenIdx[want] {
			t.Fatalf("missing exact path %q in Catalog(index): %+v", want, seenIdx)
		}
	}

	// Each emitted path must round-trip cleanly into its own distinct History and Restore!
	wantContent := map[string]string{
		leadSpace: "# Lead Space\nexact_space_probe lead_v1\n",
		plain:     "# Plain\nexact_space_probe plain_v1\n",
		tailSpace: "# Tail Space\nexact_space_probe tail_v1\n",
	}
	for _, tgt := range catTargets.Targets {
		h, err := idx.History(ctx, tgt.Path, "1")
		if err != nil {
			t.Fatalf("History(%q, '1'): %v", tgt.Path, err)
		}
		if h.Content != wantContent[tgt.Path] {
			t.Fatalf("History(%q) content=%q want %q", tgt.Path, h.Content, wantContent[tgt.Path])
		}
	}
	// Mutate only leadSpace and restore using the exact emitted path -> plain must remain untouched.
	writeDoc(t, leadSpace, "# Lead Space\nedited\n")
	if _, err := idx.Restore(ctx, leadSpace, "1"); err != nil {
		t.Fatalf("Restore(%q): %v", leadSpace, err)
	}
	if b, _ := os.ReadFile(leadSpace); string(b) != wantContent[leadSpace] {
		t.Fatalf("restored leadSpace=%q want %q", string(b), wantContent[leadSpace])
	}
	if b, _ := os.ReadFile(plain); string(b) != wantContent[plain] {
		t.Fatalf("plain file unexpectedly changed: %q", string(b))
	}
}

// TestNoNonAbsoluteIdentifiersInJSONOutput is the regression test for P1-4 / fable P2-1:
// target_id is never serialized, superseded_by emits ONLY resolved absolute paths (omitting
// unresolved root:rel or relative refs), and structural JSON walking finds zero legacy keys.
func TestNoNonAbsoluteIdentifiersInJSONOutput(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	polV2 := filepath.Join(home, "kb", "docs", "policy-v2.md")
	polRel := filepath.Join(home, "kb", "docs", "policy-rel.md")
	polKey := filepath.Join(home, "kb", "docs", "policy-key.md")
	polUnknownRoot := filepath.Join(home, "kb", "docs", "policy-removed.md")
	polMissingRel := filepath.Join(home, "kb", "docs", "policy-missing.md")

	writeDoc(t, polV2, "# Policy v2\nident_probe canonical successor\n")
	writeDoc(t, polRel, "---\ncanonical_status: superseded\nsuperseded_by: policy-v2.md\n---\n# Policy Rel\nident_probe relative successor\n")
	writeDoc(t, polKey, "---\ncanonical_status: superseded\nsuperseded_by: kb:docs/policy-v2.md\n---\n# Policy Key\nident_probe key successor\n")
	writeDoc(t, polUnknownRoot, "---\ncanonical_status: superseded\nsuperseded_by: removed:gone.md\n---\n# Policy Removed\nident_probe removed root successor\n")
	writeDoc(t, polMissingRel, "---\ncanonical_status: superseded\nsuperseded_by: nonexistent-successor.md\n---\n# Policy Missing\nident_probe missing relative successor\n")
	writeDoc(t, filepath.Join(home, "kb", "skills", "ops", "SKILL.md"), "# Ops Skill\nident_probe skill\n")
	writeDoc(t, filepath.Join(home, "kb", "skills", "ops", "checklist.md"), "# Ops Checklist\nident_probe subasset_unique_tok\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	assertStructuralAbsJSON := func(label string, v any) map[string]any {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s marshal: %v", label, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatalf("%s unmarshal: %v", label, err)
		}
		var walk func(node any, where string)
		walk = func(node any, where string) {
			switch x := node.(type) {
			case map[string]any:
				for k, val := range x {
					if k == "target_id" || k == "target_key" || k == "rel_path" {
						t.Fatalf("%s.%s: forbidden non-absolute key %q present in JSON: %s", label, where, k, string(b))
					}
					if k == "path" || k == "parent_skill_path" || k == "superseded_by" {
						s, ok := val.(string)
						if !ok || !strings.HasPrefix(s, "/") {
							t.Fatalf("%s.%s.%s: expected absolute path starting with '/', got %#v in %s", label, where, k, val, string(b))
						}
					}
					if k == "matched_subassets" {
						if arr, ok := val.([]any); ok {
							for i, elem := range arr {
								if s, ok := elem.(string); !ok || !strings.HasPrefix(s, "/") {
									t.Fatalf("%s.%s.matched_subassets[%d]: expected absolute path, got %#v", label, where, i, elem)
								}
							}
						}
					}
					walk(val, where+"."+k)
				}
			case []any:
				for i, elem := range x {
					walk(elem, fmt.Sprintf("%s[%d]", where, i))
				}
			}
		}
		walk(decoded, "root")
		return decoded
	}

	rec, err := idx.Recall(ctx, index.RecallRequest{Query: "ident_probe", IncludeSuperseded: true, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	assertStructuralAbsJSON("recall", rec)

	recSub, err := idx.Recall(ctx, index.RecallRequest{Query: "subasset_unique_tok"})
	if err != nil {
		t.Fatal(err)
	}
	assertStructuralAbsJSON("recall_subasset", recSub)

	for _, view := range []string{"l0", "index", "roots", "targets"} {
		cat, err := idx.Catalog(ctx, index.CatalogRequest{View: view, Limit: 20})
		if err != nil {
			t.Fatalf("catalog(%s): %v", view, err)
		}
		assertStructuralAbsJSON("catalog_"+view, cat)
		if view == "targets" {
			byPath := make(map[string]index.Target, len(cat.Targets))
			for _, tgt := range cat.Targets {
				byPath[tgt.Path] = tgt
			}
			if got := byPath[polRel].SupersededBy; got != polV2 {
				t.Fatalf("relative superseded_by=%q want %q", got, polV2)
			}
			if got := byPath[polKey].SupersededBy; got != polV2 {
				t.Fatalf("root:rel superseded_by=%q want %q", got, polV2)
			}
			if got := byPath[polUnknownRoot].SupersededBy; got != "" {
				t.Fatalf("unknown root superseded_by must be omitted, got %q", got)
			}
			if got := byPath[polMissingRel].SupersededBy; got != "" {
				t.Fatalf("unresolved relative superseded_by must be omitted, got %q", got)
			}
		}
	}
}

// TestSchemaCoexistenceAndOlderSchemaSelfHeal verifies Item 11 (coexistence via -s604.db suffix,
// explicit database: newer-schema refusal) and F-P2-4 (running RW Index self-heals 603 -> 604).
func TestSchemaCoexistenceAndOlderSchemaSelfHeal(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "kb", "doc.md"), "# Doc\nself_heal_probe\n")

	// 1. Default DB filename includes -s604.db suffix (isolated from v0.6.1 default filename).
	defDB := config.DefaultDBPathForHome(home)
	if !strings.HasSuffix(defDB, "-s604.db") {
		t.Fatalf("default DB path %q must end with -s604.db", defDB)
	}

	// 2. Running RW Index whose explicit DB gets downgraded to 603 on disk self-heals on next Discover.
	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 603`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()

	res, err := idx.Discover(ctx, index.DiscoverOptions{})
	if err != nil || res.Status != "ok" || !res.Rebuilt {
		t.Fatalf("running RW Index should self-heal older schema 603 -> 604: res=%+v err=%v", res, err)
	}
	rec, err := idx.Recall(ctx, index.RecallRequest{Query: "self_heal_probe"})
	if err != nil || len(rec.Targets) != 1 {
		t.Fatalf("recall after self-heal: %+v err=%v", rec, err)
	}
}

// TestRestoreRefusesSymlinkTargetThroughMissingParentDotDot is the regression test for
// residual P0-2: a normalized path traversing a symlink whose target is "missing/../a"
// fails kernel resolution and must NEVER be lexically cleaned onto an existing file "a/t.md".
// Plain deleted subdirectories (with no symlink components) under an existing resolved ancestor
// remain restorable.
func TestRestoreRefusesSymlinkTargetThroughMissingParentDotDot(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	kb := filepath.Join(home, "kb")
	aFile := filepath.Join(kb, "a", "t.md")
	delSubDir := filepath.Join(kb, "deleted_sub")
	delSubFile := filepath.Join(delSubDir, "u.md")

	writeDoc(t, aFile, "# A\na v1 backup\n")
	writeDoc(t, delSubFile, "# U\nsub v1 backup\n")

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// Update a/t.md live bytes, and create symlink kb/link -> missing/../a (kb/missing does NOT exist).
	const liveA = "# A\na v2 live bytes must stay untouched\n"
	writeDoc(t, aFile, liveA)
	if err := os.Symlink("missing/../a", filepath.Join(kb, "link")); err != nil {
		t.Fatal(err)
	}

	// Restoring <root>/link/t.md (and <root>/link/extra/t.md) MUST be refused!
	for _, p := range []string{
		filepath.Join(kb, "link", "t.md"),
		filepath.Join(kb, "link", "extra", "t.md"),
	} {
		if _, err := idx.Restore(ctx, p, "1"); err == nil {
			t.Fatalf("residual P0-2: idx.Restore(%q) succeeded through broken symlink target missing/../a", p)
		}
		if _, err := index.RestoreFromConfig(ctx, cfg, p, "1"); err == nil {
			t.Fatalf("residual P0-2: RestoreFromConfig(%q) succeeded through broken symlink target missing/../a", p)
		}
	}
	if got, _ := os.ReadFile(aFile); string(got) != liveA {
		t.Fatalf("residual P0-2: a/t.md was overwritten through broken symlink! got %q want %q", string(got), liveA)
	}

	// Deleting a plain subdirectory (no symlink components) under existing root kb still restores cleanly!
	if err := os.RemoveAll(delSubDir); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Restore(ctx, delSubFile, "1"); err != nil {
		t.Fatalf("restore into plain deleted subdirectory failed: %v", err)
	}
	if got, _ := os.ReadFile(delSubFile); string(got) != "# U\nsub v1 backup\n" {
		t.Fatalf("restored deleted_sub/u.md=%q want sub v1 backup", string(got))
	}
}
