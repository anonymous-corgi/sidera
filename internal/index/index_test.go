package index_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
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
	cfg.Backup = config.BackupConfig{Dir: ".sidera/backup", Keep: 10, MaxFileBytes: 1048576}
	return cfg
}

func TestDBRebuildOnMismatchAndCorruption(t *testing.T) {
	home := t.TempDir()
	writeDoc(t, filepath.Join(home, "docs", "hello.md"), "# Hello World\nsearchable alpha token\n")
	dbPath := filepath.Join(t.TempDir(), "cache.db")

	// 1. Legacy user_version = 7 triggers drop & rebuild.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE legacy_tbl(x TEXT); PRAGMA user_version = 7;`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	cfg := config.Default()
	cfg.Home = home
	cfg.Database = dbPath
	cfg.Roots = []config.RootConfig{{ID: "kb", Path: "docs", DefaultRole: "knowledge"}}

	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open on legacy user_version=7 failed: %v", err)
	}
	doc, err := idx.Doctor(ctx)
	if err != nil || doc.SchemaVersion != 600 || !doc.FTS5Ready || !doc.TrigramReady || !doc.IntegrityOK {
		t.Fatalf("unexpected doctor after mismatch rebuild: %+v err=%v", doc, err)
	}
	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	_ = idx.Close()

	// 2. Corrupt DB bytes trigger drop & rebuild.
	if err := os.WriteFile(dbPath, []byte("not a valid sqlite database file!!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	idx2, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open on corrupt DB failed: %v", err)
	}
	defer idx2.Close()
	resp, err := idx2.Recall(ctx, index.RecallRequest{Query: "alpha"})
	if err != nil || len(resp.Targets) != 1 {
		t.Fatalf("Recall after corruption rebuild: resp=%+v err=%v", resp, err)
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

	// Verify frontmatter, role inference, crawl defaults, and inlink_count via targets catalog.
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

	// Subasset query lifts parent SKILL.md with matched_subassets.
	rSub, err := idx.Recall(ctx, index.RecallRequest{Query: "zebra_canary_step", Explain: true})
	if err != nil || len(rSub.Targets) == 0 || rSub.Targets[0].TargetKey != "kb:skills/deploy/SKILL.md" {
		t.Fatalf("subasset collapse failed: %+v err=%v", rSub.Targets, err)
	}
	if len(rSub.Targets[0].MatchedSubassets) != 1 || rSub.Targets[0].ScoreBreakdown == nil || !rSub.Targets[0].ScoreBreakdown.LiftedFromSubasset {
		t.Fatalf("expected lifted subasset explain: %+v", rSub.Targets[0])
	}

	// Excluded and dotfiles must never appear.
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

	// English + --explain.
	en, err := idx.Recall(ctx, index.RecallRequest{Query: "rollout procedure", Explain: true})
	if err != nil || len(en.Targets) == 0 || en.Targets[0].TargetKey != "r2:deploy.md" || en.Targets[0].ScoreBreakdown == nil || en.Targets[0].ScoreBreakdown.FinalScore <= 0 {
		t.Fatalf("English recall/explain failed: %+v err=%v", en, err)
	}

	// CJK trigram / subrun query.
	cjk, err := idx.Recall(ctx, index.RecallRequest{Query: "咖啡豆的偏好"})
	if err != nil || len(cjk.Targets) == 0 || cjk.Targets[0].TargetKey != "r1:coffee.md" {
		t.Fatalf("CJK recall failed: %+v err=%v", cjk, err)
	}

	// Short 1-char CJK LIKE query.
	shortCJK, err := idx.Recall(ctx, index.RecallRequest{Query: "锁"})
	if err != nil || len(shortCJK.Targets) == 0 || shortCJK.Targets[0].TargetKey != "r1:lock.md" {
		t.Fatalf("short CJK recall failed: %+v err=%v", shortCJK, err)
	}

	// Explicit root:path disambiguates duplicate basenames.
	byPath, err := idx.Recall(ctx, index.RecallRequest{Query: "r2:deploy.md"})
	if err != nil || len(byPath.Targets) == 0 || byPath.Targets[0].TargetKey != "r2:deploy.md" {
		t.Fatalf("root:path recall failed: %+v err=%v", byPath, err)
	}

	// Filters: --root, --role, --tag.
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

	// Symbol-only query ignored.
	sym, err := idx.Recall(ctx, index.RecallRequest{Query: "??? !!!"})
	if err != nil || len(sym.Targets) != 0 || sym.Meta["query_ignored"] == nil {
		t.Fatalf("symbol-only query unexpected: %+v err=%v", sym, err)
	}
}

func TestCatalogViewsAndChangedSince(t *testing.T) {
	home := t.TempDir()
	oldFile := filepath.Join(home, "kb", "old.md")
	newFile := filepath.Join(home, "kb", "new.md")
	writeDoc(t, oldFile, "---\ntitle: Old Doc\ndescription: Legacy description for index\n---\nOld body.\n")
	writeDoc(t, newFile, "---\ntitle: New Doc\ndescription: Fresh description for index\n---\nNew body.\n")

	baseNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(oldFile, baseNow.Add(-72*time.Hour), baseNow.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newFile, baseNow.Add(-2*time.Hour), baseNow.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	cfg := makeTestConfig(t, home, config.RootConfig{ID: "kb", Path: "kb", DefaultRole: "knowledge"})
	ctx := context.Background()
	idx, err := index.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	idx.SetClock(func() time.Time { return baseNow })

	if _, err := idx.Discover(ctx, index.DiscoverOptions{}); err != nil {
		t.Fatal(err)
	}

	// l0 view.
	l0, err := idx.Catalog(ctx, index.CatalogRequest{View: "l0", MaxTokens: 500})
	if err != nil || len(l0.Roots) != 1 || l0.Roots[0].TargetCount != 2 || len(l0.Scopes) != 1 {
		t.Fatalf("l0 unexpected: %+v err=%v", l0, err)
	}
	// roots view.
	roots, err := idx.Catalog(ctx, index.CatalogRequest{View: "roots"})
	if err != nil || len(roots.Roots) != 1 || roots.Roots[0].RootID != "kb" {
		t.Fatalf("roots unexpected: %+v err=%v", roots, err)
	}
	// index view with max-tokens cap.
	catIdx, err := idx.Catalog(ctx, index.CatalogRequest{View: "index", MaxTokens: 30})
	if err != nil || catIdx.TargetsTotal != 2 || !catIdx.Truncated || len(catIdx.IndexEntries) >= 2 {
		t.Fatalf("index max-tokens truncation unexpected: %+v err=%v", catIdx, err)
	}
	catIdxFull, err := idx.Catalog(ctx, index.CatalogRequest{View: "index"})
	if err != nil || len(catIdxFull.IndexEntries) != 2 || catIdxFull.IndexEntries[0].WhenToUse != "Fresh description for index" {
		t.Fatalf("index full unexpected: %+v err=%v", catIdxFull, err)
	}
	// targets view with changed-since 24h returns only new.md.
	recent, err := idx.Catalog(ctx, index.CatalogRequest{View: "targets", ChangedSince: "24h"})
	if err != nil || len(recent.Targets) != 1 || recent.Targets[0].TargetKey != "kb:new.md" {
		t.Fatalf("changed-since 24h unexpected: %+v err=%v", recent, err)
	}
	// targets view with changed-since 7d returns both.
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

	// Delete healthy file and chmod 000 locked/ subtree.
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

	// Removing root from config removes its cached targets on reopen.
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
	// Verify no leftover temp files in backup dir.
	_ = filepath.WalkDir(filepath.Join(home, ".sidera", "backup"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), ".sidera-tmp-") {
			t.Errorf("leftover temp file in backup: %s", p)
		}
		return nil
	})
}
