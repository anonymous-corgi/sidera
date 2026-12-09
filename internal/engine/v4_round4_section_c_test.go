package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound4_139_RelativePathsDefaultOverlayDoctorAndMissingOverlayExport(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	cfgDir := filepath.Join(tmp, "configs")
	polDir := filepath.Join(tmp, "policies")
	wsDir := filepath.Join(tmp, "workspace")
	otherCwd := filepath.Join(tmp, "elsewhere")
	for _, d := range []string{cfgDir, polDir, wsDir, otherCwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "note.md"), []byte("# Note\nBody content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	polBody := `max_diff_lines_default: 100
risk_classes:
  doc_update:
    max_diff_lines: 100
path_rules:
  - glob: "**/*.md"
    risk_class: doc_update
`
	if err := os.WriteFile(filepath.Join(polDir, "guardian.yaml"), []byte(polBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgYAML := `version: 1
database:
  path: ./data/memory.db
curation:
  file: ./curation.yaml
proposal_store:
  dir: ./proposal-store
governance:
  human_actors:
    - alice-op
write_roots:
  - id: ws
    path: ../workspace
    access_mode: read_write
    promotion_policy: guardian
    policy_file: ../policies/guardian.yaml
`
	cfgPath := filepath.Join(cfgDir, "memory.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// #139a & #139b: Load config from a completely unrelated working directory;
	// every relative path must anchor to cfgDir (not process CWD!).
	origWD, _ := os.Getwd()
	if err := os.Chdir(otherCwd); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loaded.Database.Path != filepath.Join(cfgDir, "data", "memory.db") {
		t.Fatalf("#139a: database.path=%q, want %q", loaded.Database.Path, filepath.Join(cfgDir, "data", "memory.db"))
	}
	if loaded.Curation.File != filepath.Join(cfgDir, "curation.yaml") {
		t.Fatalf("#139a: curation.file=%q, want %q", loaded.Curation.File, filepath.Join(cfgDir, "curation.yaml"))
	}
	if loaded.ProposalStore.Dir != filepath.Join(cfgDir, "proposal-store") {
		t.Fatalf("#139a: proposal_store.dir=%q, want %q", loaded.ProposalStore.Dir, filepath.Join(cfgDir, "proposal-store"))
	}
	if loaded.WriteRoots[0].PolicyFile != filepath.Join(polDir, "guardian.yaml") {
		t.Fatalf("#139b: policy_file=%q, want %q", loaded.WriteRoots[0].PolicyFile, filepath.Join(polDir, "guardian.yaml"))
	}

	eng, err := engine.Open(ctx, loaded)
	if err != nil {
		t.Fatalf("engine.Open: %v", err)
	}
	if polErrs := eng.ValidateRootPolicies(ctx); len(polErrs) != 0 {
		t.Fatalf("#139b: expected valid resolved policy_file, got policy_errors=%v", polErrs)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "note.md",
		Actor:           "guardian-agent",
		EnrichedSummary: "Curated before overlay vanished",
		Aliases:         []string{"重要笔记"},
		VerifiedAt:      "2026-12-01T00:00:00Z",
		CanonicalStatus: "archived",
	}); err != nil {
		t.Fatalf("curate: %v", err)
	}

	// #139 + #143: Delete curation.yaml while SQLite still holds curated rows;
	// next presaturate must auto-export them into curation.yaml + warn instead of wiping!
	if err := os.Remove(loaded.Curation.File); err != nil {
		t.Fatal(err)
	}
	pres, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if pres.Meta["curation_exported"] != 1 {
		t.Fatalf("#139/#143: expected curation_exported=1, got meta=%+v", pres.Meta)
	}
	if _, err := os.Stat(loaded.Curation.File); err != nil {
		t.Fatalf("#139/#143: expected curation.yaml to be auto-exported: %v", err)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Targets) != 1 || cat.Targets[0].EnrichedSummary != "Curated before overlay vanished" || cat.Targets[0].CanonicalStatus != "archived" {
		t.Fatalf("#139/#143: SQLite curation was wiped instead of preserved: %+v", cat.Targets)
	}
	_ = eng.Close()

	// #139c: Default curation.yaml path must agree between -c memory.yaml and SIDERA_DB=...
	// when no pre-existing <config_dir>/curation.yaml exists (#158b preserves legacy sibling overlays).
	dbDir := filepath.Join(tmp, "shared-db")
	freshCfgDir := filepath.Join(tmp, "fresh-configs")
	_ = os.MkdirAll(dbDir, 0o755)
	_ = os.MkdirAll(freshCfgDir, 0o755)
	cfgNoCur := config.Default()
	cfgNoCur.LoadedFrom = filepath.Join(freshCfgDir, "other.yaml")
	cfgNoCur.Database.Path = filepath.Join(dbDir, "memory.db")
	engA, err := engine.Open(ctx, cfgNoCur)
	if err != nil {
		t.Fatal(err)
	}
	pathA := engA.CurationFilePath()
	_ = engA.Close()

	cfgEnvDB := config.Default()
	cfgEnvDB.Database.Path = filepath.Join(dbDir, "memory.db")
	engB, err := engine.Open(ctx, cfgEnvDB)
	if err != nil {
		t.Fatal(err)
	}
	pathB := engB.CurationFilePath()
	_ = engB.Close()

	if pathA != pathB || pathA != filepath.Join(dbDir, "curation.yaml") {
		t.Fatalf("#139c: default curation path diverged: config=%q vs SIDERA_DB=%q", pathA, pathB)
	}
}

func TestRound4_140_PartialCrawlProtectionsAndNeedsPresaturate(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "rootA")
	rootB := filepath.Join(tmp, "rootB")
	deepDir := filepath.Join(rootA, "a", "b", "c", "d", "e", "f")
	for _, d := range []string{deepDir, rootB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 5; i++ {
		name := filepath.Join(rootA, "doc"+string(rune('0'+i))+".md")
		_ = os.WriteFile(name, []byte("# Doc\nbody\n"), 0o644)
	}
	_ = os.WriteFile(filepath.Join(deepDir, "deep.md"), []byte("# Deep\nDeep content.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootB, "b.md"), []byte("# RootB\ncontent\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{
		{ID: "ra", Path: rootA, AccessMode: "scan_only"},
		{ID: "rb", Path: rootB, AccessMode: "scan_only"},
	}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Crawl with max_depth=8 so deep.md is indexed.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", MaxDepth: 8}); err != nil {
		t.Fatal(err)
	}

	// Grow doc1.md past 256 KiB, then run default max_depth=5 crawl:
	// neither doc1.md (oversized) nor deep.md (deeper than max_depth=5) may be marked missing!
	bigBuf := make([]byte, 300*1024)
	for i := range bigBuf {
		bigBuf[i] = 'a'
	}
	_ = os.WriteFile(filepath.Join(rootA, "doc1.md"), bigBuf, 0o644)

	pres1, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", MaxDepth: 5})
	if err != nil {
		t.Fatal(err)
	}
	if pres1.Meta["skipped_files"] == nil {
		t.Fatalf("#140a: expected skipped_files in Meta for oversized doc1.md, got %+v", pres1.Meta)
	}
	cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	for _, tgt := range cat.Targets {
		if (tgt.RelPath == "doc1.md" || strings.HasSuffix(tgt.RelPath, "deep.md")) && tgt.Status != "active" {
			t.Fatalf("#140a: %s was falsely marked %q", tgt.RelPath, tgt.Status)
		}
	}

	// Empty rootA completely (simulating unmounted NAS mount): bulk mark-missing must be skipped!
	for i := 1; i <= 5; i++ {
		_ = os.Remove(filepath.Join(rootA, "doc"+string(rune('0'+i))+".md"))
	}
	_ = os.RemoveAll(filepath.Join(rootA, "a"))

	presEmpty, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if presEmpty.Meta["missing_marked"] != nil {
		t.Fatalf("#140a: empty root should NOT bulk-mark targets missing without force, got meta=%+v", presEmpty.Meta)
	}
	if presEmpty.Meta["warnings"] == nil {
		t.Fatalf("#140a: expected warning on empty root, got meta=%+v", presEmpty.Meta)
	}

	// #140b: Remove rootB dir so it's unavailable; crawl must report skipped_roots!
	_ = os.RemoveAll(rootB)
	presMissingRoot, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if presMissingRoot.Meta["skipped_roots"] == nil {
		t.Fatalf("#140b: expected skipped_roots when rootB is unavailable, got meta=%+v", presMissingRoot.Meta)
	}
}

func TestRound4_141_PolicyMarkdownAndConfigVisibleToCrawlRecallAndDriftButWriteWalled(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(rootDir, "governance-policy.md")
	polContent := `---
max_diff_lines_default: 100
risk_classes:
  doc_update:
    max_diff_lines: 100
path_rules:
  - glob: "**/*.md"
    risk_class: doc_update
---
# Workspace Governance Policy

Every engineering runbook requires a unique-policy-beacon-xyz789 check before deploy.
`
	if err := os.WriteFile(polPath, []byte(polContent), 0o644); err != nil {
		t.Fatal(err)
	}
	memYAMLPath := filepath.Join(rootDir, "memory.yaml")
	memYAML := "version: 1\n"
	if err := os.WriteFile(memYAMLPath, []byte(memYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.LoadedFrom = memYAMLPath
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "ws",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "guardian",
		PolicyFile:      "governance-policy.md",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// #141a: Markdown policy prose must be indexed and recallable!
	rec, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "unique-policy-beacon-xyz789",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Targets) == 0 || rec.Targets[0].RelPath != "governance-policy.md" {
		t.Fatalf("#141a: expected governance-policy.md in recall results, got %+v", rec.Targets)
	}

	// #141b: Hand edits to policy_file and memory.yaml MUST show up in check_drift!
	_ = os.WriteFile(polPath, []byte(polContent+"\nHand edit.\n"), 0o644)
	_ = os.WriteFile(memYAMLPath, []byte("version: 1\n# hand edit\n"), 0o644)
	drift, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:             "check_drift",
		IncludeUntracked: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	seenMod := map[string]bool{}
	for _, d := range drift.Drift {
		if d.Kind == "modified" {
			seenMod[d.RelPath] = true
		}
	}
	if !seenMod["governance-policy.md"] || !seenMod["memory.yaml"] {
		t.Fatalf("#141b: expected modified drift for governance-policy.md and memory.yaml, got %+v", drift.Drift)
	}

	// Write wall MUST still reject proposals targeting governance-policy.md or memory.yaml!
	for _, target := range []string{"governance-policy.md", "memory.yaml"} {
		_, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode:  "propose",
			Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				Kind:       "file_patch",
				ChangeKind: "modify",
				RiskClass:  "doc_update",
				TargetRef:  "ws:" + target,
				Summary:    "Try to overwrite control plane",
				Rationale:  "Should be refused",
				Payload:    map[string]any{"content": "hacked\n"},
			},
		})
		if err == nil {
			t.Fatalf("#141: expected write wall to refuse proposal targeting %q", target)
		}
	}
}

func TestRound4_142_RenameCurationConflictMergeAndForce(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "old.md"), []byte("# Old\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "new.md"), []byte("# New\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "old.md",
		Actor:           "guardian-agent",
		EnrichedSummary: "Old summary",
		Aliases:         []string{"old-alias"},
		VerifiedAt:      "2026-11-01T00:00:00Z",
		CanonicalStatus: "archived",
	})
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "new.md",
		Actor:           "guardian-agent",
		EnrichedSummary: "Fresh new summary",
		Aliases:         []string{"new-alias"},
		CanonicalStatus: "canonical",
	})

	// 1. Default rename onto existing curated key MUST fail with ErrConflict.
	_, err = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:     "rename_curation",
		RootID:   "ws",
		RelPath:  "old.md",
		RenameTo: "new.md",
		Actor:    "guardian-agent",
	})
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#142: expected ErrConflict when destination already curated, got %v", err)
	}

	// 2. --merge preserves destination fields, fills empty fields (VerifiedAt), and unions aliases!
	merged, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:          "rename_curation",
		RootID:        "ws",
		RelPath:       "old.md",
		RenameTo:      "new.md",
		MergeCuration: true,
		Actor:         "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#142 --merge failed: %v", err)
	}
	got := merged.Targets[0]
	if got.EnrichedSummary != "Fresh new summary" || got.CanonicalStatus != "canonical" || got.VerifiedAt != "2026-11-01T00:00:00Z" || len(got.Aliases) != 2 {
		t.Fatalf("#142 --merge unexpected result: %+v", got)
	}
}

func TestRound4_143_BrokenYAMLPreservationInboundLinksAndHeuristicCycle(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "spec-v1.md"), []byte("# Spec V1\nActive spec.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "spec-v2.md"), []byte("# Spec V2\nExperimental spec.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "referrer.md"), []byte("# Referrer\nSee future-guide.md for setup.\n"), 0o644)

	polPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(polPath, []byte("max_diff_lines_default: 100\nrisk_classes:\n  doc_update:\n    max_diff_lines: 100\npath_rules:\n  - glob: \"docs/**\"\n    risk_class: doc_update\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "ws",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "guardian",
		PolicyFile:      polPath,
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// #143c: Initially heuristic sets spec-v1 -> superseded_heuristic (pointing at spec-v2).
	// Curating spec-v2 with superseded_by: ws:docs/spec-v1.md MUST NOT fail as a cycle!
	w := 1.6
	supResp, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "docs/spec-v2.md",
		Actor:           "guardian-agent",
		SupersededBy:    "ws:docs/spec-v1.md",
		KnowledgeKind:   "fact_sheet",
		Volatility:      "stateful",
		AuthorityWeight: &w,
		Role:            "domain",
	})
	if err != nil {
		t.Fatalf("#143c: curating heuristic head as superseded by older version failed: %v", err)
	}
	if supResp.Targets[0].CanonicalStatus != "superseded" || supResp.Targets[0].SupersededBy != "ws:docs/spec-v1.md" {
		t.Fatalf("#143c: unexpected spec-v2 state: %+v", supResp.Targets[0])
	}
	// Verify spec-v1 is no longer stuck in superseded_heuristic -> spec-v2!
	cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	for _, tgt := range cat.Targets {
		if tgt.TargetKey == "ws:docs/spec-v1.md" && tgt.CanonicalStatus == "superseded_heuristic" {
			t.Fatalf("#143c: spec-v1 remained superseded_heuristic pointing at curated superseded spec-v2: %+v", tgt)
		}
	}

	// #143b: Create future-guide.md and index it incrementally via upsert_target;
	// inbound link from docs/referrer.md must appear immediately!
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "future-guide.md"), []byte("# Future Guide\nDetails.\n"), 0o644)
	upNew, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:    "upsert_target",
		RootID:  "ws",
		RelPath: "docs/future-guide.md",
		Actor:   "guardian-agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	if upNew.Targets[0].InlinkCount != 1 {
		t.Fatalf("#143b: expected incremental inbound link count=1 from referrer.md, got %d", upNew.Targets[0].InlinkCount)
	}

	// #143a: Corrupt curation.yaml, apply a proposal to docs/spec-v2.md, and verify
	// canonical_status, knowledge_kind, volatility, authority_weight, and role all survive!
	origBytes, _ := os.ReadFile(filepath.Join(rootDir, "docs", "spec-v2.md"))
	prop, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "doc_update",
			TargetRef:  "ws:docs/spec-v2.md",
			BaseSHA:    shaHex(string(origBytes)),
			Summary:    "Minor tweak",
			Rationale:  "Test broken curation.yaml preservation",
			Patch:      "--- a/docs/spec-v2.md\n+++ b/docs/spec-v2.md\n@@ -1,2 +1,2 @@\n # Spec V2\n-Experimental spec.\n+Experimental spec updated.\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(eng.CurationFilePath(), []byte("version: [broken yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		Mode:             "single",
		ProposalID:       prop.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: prop.Proposal.PatchRev,
		ExpectedPatchSHA: prop.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	}); err != nil {
		t.Fatalf("resolve under broken curation.yaml: %v", err)
	}
	catAfter, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	for _, tgt := range catAfter.Targets {
		if tgt.TargetKey == "ws:docs/spec-v2.md" {
			if tgt.CanonicalStatus != "superseded" || tgt.KnowledgeKind != "fact_sheet" || tgt.Volatility != "stateful" || tgt.Role != "domain" || tgt.AuthorityWeight < 1.59 {
				t.Fatalf("#143a: broken curation.yaml re-index reset curated columns: %+v", tgt)
			}
		}
	}
}

func TestRound4_81_PresaturateThenConfigAdoptsRootID(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "notes")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "alpha.md"), []byte("# Alpha\nSee beta.md.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "beta.md"), []byte("# Beta\nDetails.\n"), 0o644)

	dbPath := filepath.Join(tmp, "memory.db")

	// Step 1: Ad-hoc presaturate without config root_id (generates notes-<hash>).
	cfg1 := config.Default()
	cfg1.Database.Path = dbPath
	eng1, err := engine.Open(ctx, cfg1)
	if err != nil {
		t.Fatal(err)
	}
	pres, err := eng1.Discover(ctx, memory.DiscoverRequest{
		Mode:      "presaturate",
		RootPaths: []string{rootDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pres.Targets) != 2 {
		t.Fatalf("expected 2 targets, got %d", len(pres.Targets))
	}
	oldRootID := pres.Targets[0].RootID
	if oldRootID == "kb" {
		t.Fatalf("expected generated root_id != kb")
	}
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          oldRootID,
		RelPath:         "beta.md",
		Actor:           "guardian-agent",
		EnrichedSummary: "Survives root adoption",
	}); err != nil {
		t.Fatal(err)
	}
	_ = eng1.Close()

	// Step 2: Declare explicit id: kb for the exact same path in memory.yaml;
	// Open MUST adopt kb cleanly across SQLite and curation.yaml without conflict!
	cfg2 := config.Default()
	cfg2.Database.Path = dbPath
	cfg2.ScanRoots = []config.RootConfig{{
		ID:         "kb",
		Path:       rootDir,
		AccessMode: "scan_only",
	}}
	eng2, err := engine.Open(ctx, cfg2)
	if err != nil {
		t.Fatalf("#81: expected config open to adopt ad-hoc root_id cleanly, got error: %v", err)
	}
	defer eng2.Close()

	cat, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Targets) != 2 {
		t.Fatalf("#81: expected 2 targets after adoption, got %d", len(cat.Targets))
	}
	foundBeta := false
	for _, tgt := range cat.Targets {
		if tgt.RootID != "kb" {
			t.Fatalf("#81: expected adopted root_id=kb, got %+v", tgt)
		}
		if tgt.TargetKey == "kb:beta.md" {
			foundBeta = true
			if tgt.EnrichedSummary != "Survives root adoption" || tgt.InlinkCount != 1 {
				t.Fatalf("#81: expected beta curation + inlink preserved, got %+v", tgt)
			}
		}
	}
	if !foundBeta {
		t.Fatalf("#81: kb:beta.md not found after adoption: %+v", cat.Targets)
	}
}
