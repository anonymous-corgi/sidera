package engine_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound5_155b_161_HumanReviewAndGuardianRevertAndMaintenanceHuman(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	hrDir := filepath.Join(tmp, "hr")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "rules"), 0o755)
	_ = os.MkdirAll(hrDir, 0o755)

	docPath := filepath.Join(wsDir, "docs", "guide.md")
	rulePath := filepath.Join(wsDir, "rules", "core.md")
	hrPath := filepath.Join(hrDir, "note.md")
	_ = os.WriteFile(docPath, []byte("# Guide\nline1\n"), 0o644)
	_ = os.WriteFile(rulePath, []byte("# Rule\nkeep\n"), 0o644)
	_ = os.WriteFile(hrPath, []byte("# HR\nold\n"), 0o644)

	policyPath := filepath.Join(wsDir, ".sidera-policy.yaml")
	_ = os.WriteFile(policyPath, []byte(`
risk_classes:
  doc_update:
    quorum: 1
    max_diff_lines: 50
  policy_rule:
    human_only: true
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
  - glob: "rules/**"
    risk_class: policy_rule
    protected: true
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.GuardianLiveApply = true
	// #161 bullet 3: configured human whose name contains "maintenance" must be
	// treated as a human (human_actors takes precedence over isGuardianActor).
	cfg.Governance.HumanActors = []string{"maintenance-lead"}
	cfg.WriteRoots = []config.RootConfig{
		{ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml"},
		{ID: "hr", Path: hrDir, AccessMode: "read_write", PromotionPolicy: "human_review"},
	}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// 1. Worker proposes Tier-1 doc edit; guardian-agent applies it.
	p1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "ws", TargetRef: "ws:docs/guide.md",
			Summary: "update guide", BaseSHA: shaHex("# Guide\nline1\n"),
			Patch: "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,3 @@\n # Guide\n line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	app1, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       p1.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: p1.Proposal.PatchRev,
		ExpectedPatchSHA: p1.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	})
	if err != nil || app1.Status != "applied" {
		t.Fatalf("guardian apply Tier-1: err=%v res=%+v", err, app1)
	}

	// #161 bullet 2: neither the proposal author (worker-1) nor another worker (worker-2)
	// may revert a guardian-applied write on a guardian root.
	for _, bad := range []string{"worker-1", "worker-2"} {
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: p1.Proposal.ProposalID, Decision: "revert", Actor: bad,
		}); err == nil {
			t.Fatalf("#161: expected worker %q to be refused on guardian revert", bad)
		}
	}
	// Guardian session (not the author) can revert cleanly.
	if revRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p1.Proposal.ProposalID, Decision: "revert", Actor: "guardian-agent", Reason: "rollback",
	}); err != nil || revRes.Status != "reverted" {
		t.Fatalf("#161: guardian-agent should be able to revert worker-1's guardian-applied write: err=%v res=%+v", err, revRes)
	}

	// 2. #161 bullet 3: configured human "maintenance-lead" succeeds on Tier-2 protected path!
	p2, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "ws", TargetRef: "ws:rules/core.md",
			Summary: "update rule", BaseSHA: shaHex("# Rule\nkeep\n"),
			Patch: "--- a/rules/core.md\n+++ b/rules/core.md\n@@ -1,2 +1,3 @@\n # Rule\n keep\n+added\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	app2, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       p2.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		AllowProtected:   true,
		ExpectedPatchRev: p2.Proposal.PatchRev,
		ExpectedPatchSHA: p2.Proposal.PatchSHA,
		Actor:            "maintenance-lead",
	})
	if err != nil || app2.Status != "applied" {
		t.Fatalf("#161: configured human 'maintenance-lead' must be allowed on Tier-2 protected path, got err=%v res=%+v", err, app2)
	}

	// 3. #161 bullet 3: configured human "maintenance-lead" also succeeds on human_review approve & revert!
	p3, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "hr", TargetRef: "hr:note.md",
			Summary: "update hr note", BaseSHA: shaHex("# HR\nold\n"),
			Patch: "--- a/note.md\n+++ b/note.md\n@@ -1,2 +1,3 @@\n # HR\n old\n+new\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p3.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, Actor: "maintenance-lead",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#161: maintenance-lead must be allowed on human_review approve: err=%v res=%+v", err, res)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p3.Proposal.ProposalID, Decision: "revert", Actor: "maintenance-lead",
	}); err != nil || res.Status != "reverted" {
		t.Fatalf("#161: maintenance-lead must be allowed on human_review revert: err=%v res=%+v", err, res)
	}

	// 4. #161 bullet 3: Tier-1 proposal authored by configured human "maintenance-lead" is NOT treated as guardian-authored.
	p4, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "maintenance-lead",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "ws", TargetRef: "ws:docs/guide.md",
			Summary: "human-authored guide edit", BaseSHA: shaHex("# Guide\nline1\n"),
			Patch: "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,3 @@\n # Guide\n line1\n+from-human\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       p4.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: p4.Proposal.PatchRev,
		ExpectedPatchSHA: p4.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#161: guardian-agent should be able to apply Tier-1 proposal authored by human 'maintenance-lead': err=%v res=%+v", err, res)
	}

	// 5. #155b: unconfigured human_review root refuses reject and revert for "human" too,
	// and mentions governance.human_actors in both refusal and reflect awaiting_human_reason.
	hrOnlyDir := filepath.Join(tmp, "hr-only")
	_ = os.MkdirAll(hrOnlyDir, 0o755)
	_ = os.WriteFile(filepath.Join(hrOnlyDir, "a.md"), []byte("# A\n"), 0o644)
	cfgNoGov := config.Default()
	cfgNoGov.Database.Path = filepath.Join(tmp, "nogov.db")
	cfgNoGov.WriteRoots = []config.RootConfig{{ID: "hr", Path: hrOnlyDir, AccessMode: "read_write", PromotionPolicy: "human_review"}}
	engNoGov, err := engine.Open(ctx, cfgNoGov)
	if err != nil {
		t.Fatal(err)
	}
	defer engNoGov.Close()
	pNoGov, err := engNoGov.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "hr", TargetRef: "hr:a.md",
			Summary: "edit a", BaseSHA: shaHex("# A\n"),
			Patch: "--- a/a.md\n+++ b/a.md\n@@ -1 +1,2 @@\n # A\n+b\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engNoGov.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pNoGov.Proposal.ProposalID, Decision: "reject", Actor: "human",
	}); err == nil || !strings.Contains(err.Error(), "governance.human_actors") {
		t.Fatalf("#155b: expected reject with actor=human on unconfigured human_review root to name governance.human_actors, got %v", err)
	}
	diag, err := engNoGov.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.PendingProposals) != 1 || !strings.Contains(diag.PendingProposals[0].AwaitingHumanReason, "governance.human_actors") {
		t.Fatalf("#155b: expected awaiting_human_reason to note empty governance.human_actors, got %+v", diag.PendingProposals)
	}
}

func TestRound5_156_BasenameCollisionVsUniqueAndFullPath(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")

	// 10 skills/*/SKILL.md + 1 doc about SKILL.md frontmatter fields.
	for i := 0; i < 10; i++ {
		dir := filepath.Join(wsDir, "skills", fmt.Sprintf("skill-%02d", i))
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(fmt.Sprintf("# Skill %02d\nRoutine checklist for task %02d.\n", i, i)), 0o644)
	}
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "skill-frontmatter.md"), []byte("# SKILL.md Frontmatter Fields\nEvery SKILL.md header defines frontmatter fields: name, description, and trigger keywords.\n"), 0o644)

	// 8 roles/<name>/ROLE.md.
	roleNames := []string{"alpha", "beta", "gamma", "delta", "oncall", "release", "security", "zeta"}
	for _, rn := range roleNames {
		dir := filepath.Join(wsDir, "roles", rn)
		_ = os.MkdirAll(dir, 0o755)
		body := fmt.Sprintf("# %s Role\nStandard responsibilities for %s.\n", rn, rn)
		if rn == "oncall" {
			body = "# Oncall Role\nCovers oncall triage, incident escalation, and alert response.\n"
		}
		_ = os.WriteFile(filepath.Join(dir, "ROLE.md"), []byte(body), 0o644)
	}

	// Unique filename ops/deploy.md.
	_ = os.MkdirAll(filepath.Join(wsDir, "ops"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "ops", "deploy.md"), []byte("# Release Steps\nRun canary checks before traffic cutover.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	// Mark skill-00/SKILL.md superseded.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "skills/skill-00/SKILL.md",
		Actor: "guardian-agent", CanonicalStatus: "superseded", SupersededBy: "ws:skills/skill-01/SKILL.md",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. "SKILL.md frontmatter fields" -> docs/skill-frontmatter.md must be Top-1,
	//    and superseded skill-00/SKILL.md must NOT be surfaced at top.
	r1, err := eng.Recall(ctx, memory.RecallRequest{Query: "SKILL.md frontmatter fields", Limit: 8, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.Targets) == 0 || r1.Targets[0].RelPath != "docs/skill-frontmatter.md" {
		t.Fatalf("#156: expected docs/skill-frontmatter.md Top-1 for 'SKILL.md frontmatter fields', got %+v", r1.Targets)
	}
	for _, tgt := range r1.Targets {
		if tgt.RelPath == "skills/skill-00/SKILL.md" {
			t.Fatalf("#156: superseded skill-00/SKILL.md should not bypass hiding on ambiguous basename query, got %+v", r1.Targets)
		}
	}

	// 2. All three ROLE.md queries must return roles/oncall/ROLE.md as Top-1!
	for _, q := range []string{
		"which ROLE.md covers oncall triage",
		"oncall ROLE.md",
		"roles/oncall/ROLE.md",
	} {
		r, err := eng.Recall(ctx, memory.RecallRequest{Query: q, Limit: 8, SkipTelemetry: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Targets) == 0 || r.Targets[0].RelPath != "roles/oncall/ROLE.md" {
			t.Fatalf("#156: expected roles/oncall/ROLE.md Top-1 for %q, got %+v", q, r.Targets)
		}
	}

	// 3. Unique basename "deploy.md" still boosts ops/deploy.md to Top-1.
	r3, err := eng.Recall(ctx, memory.RecallRequest{Query: "deploy.md", Limit: 5, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r3.Targets) == 0 || r3.Targets[0].RelPath != "ops/deploy.md" {
		t.Fatalf("#156: expected unique basename 'deploy.md' to return ops/deploy.md Top-1, got %+v", r3.Targets)
	}
}

func TestRound5_157_SingleRuneCJKAfterStopSplit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "go-lock.md"), []byte("# Go 锁机制\n介绍互斥锁和读写锁的基本原则。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "dist-lock.md"), []byte("# 分布式锁\n使用租约机制避免死锁。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "redis-usage.md"), []byte("# Redis 用法\n连接池与超时配置指南。\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Recall(ctx, memory.RecallRequest{Query: "锁怎么用", Limit: 5, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Targets) < 2 {
		t.Fatalf("#157: expected '锁怎么用' to return both lock docs, got %+v", res.Targets)
	}
	foundGo, foundDist := false, false
	for _, tgt := range res.Targets {
		if tgt.RelPath == "go-lock.md" {
			foundGo = true
		}
		if tgt.RelPath == "dist-lock.md" {
			foundDist = true
		}
	}
	if !foundGo || !foundDist {
		t.Fatalf("#157: expected both go-lock.md and dist-lock.md for '锁怎么用', got %+v", res.Targets)
	}
}

func TestRound5_158_CurationFullExportLegacyDefaultAndMissingParentDir(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "a.md"), []byte("# A\nPlain doc content.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "b.md"), []byte("# B\nUncurated sibling doc.\n"), 0o644)
	// Also include an uncurated version family so export must NOT export auto-computed superseded_heuristic!
	_ = os.WriteFile(filepath.Join(wsDir, "plan-v1.md"), []byte("# Plan V1\nOld version.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "plan-v2.md"), []byte("# Plan V2\nNew version.\n"), 0o644)

	// (a) Full-column export when curation.yaml vanishes: role, title, tags, knowledge_kind, volatility preserved!
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "db-a", "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:          "upsert_target",
		RootID:        "ws",
		RelPath:       "a.md",
		Actor:         "guardian-agent",
		Role:          "domain",
		Title:         "Router handbook",
		Tags:          []string{"network"},
		KnowledgeKind: "fact_sheet",
		Volatility:    "stateful",
	}); err != nil {
		t.Fatalf("curate a.md: %v", err)
	}
	curPath := eng.CurationFilePath()
	if err := os.Remove(curPath); err != nil {
		t.Fatal(err)
	}
	pres, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if pres.Meta["curation_exported"] != 1 {
		t.Fatalf("#158a: expected exactly 1 curated target exported (not uncurated b.md), got meta=%+v", pres.Meta)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	var gotA *memory.TargetSummary
	for i := range cat.Targets {
		if cat.Targets[i].RelPath == "a.md" {
			gotA = &cat.Targets[i]
		}
	}
	if gotA == nil || gotA.Role != "domain" || gotA.Title != "Router handbook" ||
		gotA.KnowledgeKind != "fact_sheet" || gotA.Volatility != "stateful" ||
		len(gotA.Tags) != 1 || gotA.Tags[0] != "network" {
		t.Fatalf("#158a: curated columns lost on overlay export/replay: %+v", gotA)
	}
	_ = eng.Close()

	// (b) Trigger 1: upgrade from pre-v6 where <config_dir>/curation.yaml exists and curation.file is unset.
	legacyCfgDir := filepath.Join(tmp, "legacy-cfg")
	legacyDBDir := filepath.Join(tmp, "legacy-db")
	_ = os.MkdirAll(legacyCfgDir, 0o755)
	_ = os.MkdirAll(legacyDBDir, 0o755)
	legacyCurPath := filepath.Join(legacyCfgDir, "curation.yaml")
	_ = os.WriteFile(legacyCurPath, []byte(`version: 1
targets:
  "ws:a.md":
    role: domain
    title: "Router handbook"
    tags: ["network"]
    knowledge_kind: fact_sheet
    volatility: stateful
`), 0o644)
	cfgLegacy := config.Default()
	cfgLegacy.LoadedFrom = filepath.Join(legacyCfgDir, "memory.yaml")
	cfgLegacy.Database.Path = filepath.Join(legacyDBDir, "memory.db")
	cfgLegacy.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	engLeg, err := engine.Open(ctx, cfgLegacy)
	if err != nil {
		t.Fatal(err)
	}
	if engLeg.CurationFilePath() != legacyCurPath {
		t.Fatalf("#158b: expected existing <config_dir>/curation.yaml %q to stay active, got %q", legacyCurPath, engLeg.CurationFilePath())
	}
	if _, err := engLeg.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	catLeg, err := engLeg.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	var legA *memory.TargetSummary
	for i := range catLeg.Targets {
		if catLeg.Targets[i].RelPath == "a.md" {
			legA = &catLeg.Targets[i]
		}
	}
	if legA == nil || legA.Role != "domain" || legA.Title != "Router handbook" || legA.KnowledgeKind != "fact_sheet" || legA.Volatility != "stateful" {
		t.Fatalf("#158b: legacy <config_dir>/curation.yaml was ignored: %+v", legA)
	}
	_ = engLeg.Close()

	// (c) Trigger 2: explicit curation.file whose parent directory is missing for one run
	//     must NOT recreate the directory, must warn, and must preserve SQLite curation!
	missingParent := filepath.Join(tmp, "unmounted-share")
	missingCur := filepath.Join(missingParent, "curation.yaml")
	cfgMissing := config.Default()
	cfgMissing.Database.Path = filepath.Join(tmp, "db-a", "memory.db") // reuse SQLite with curated a.md
	cfgMissing.Curation.File = missingCur
	cfgMissing.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	engMiss, err := engine.Open(ctx, cfgMissing)
	if err != nil {
		t.Fatal(err)
	}
	defer engMiss.Close()
	presMiss, err := engMiss.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(missingParent); !os.IsNotExist(statErr) {
		t.Fatalf("#158b: crawl must NOT create missing parent dir %q for explicit curation.file", missingParent)
	}
	if presMiss.Meta["warnings"] == nil {
		t.Fatalf("#158b: expected warning when explicit curation.file parent dir is missing, got meta=%+v", presMiss.Meta)
	}
	catMiss, err := engMiss.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	var missA *memory.TargetSummary
	for i := range catMiss.Targets {
		if catMiss.Targets[i].RelPath == "a.md" {
			missA = &catMiss.Targets[i]
		}
	}
	if missA == nil || missA.Role != "domain" || missA.Title != "Router handbook" || missA.KnowledgeKind != "fact_sheet" || missA.Volatility != "stateful" {
		t.Fatalf("#158b: SQLite curation should be preserved when explicit curation.file parent dir is missing: %+v", missA)
	}
}

func TestRound5_159_ExcludedRowsMarkedMissingAndStaleRuntimeRootClearsMarker(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "archive"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "live.md"), []byte("# Live Guide\nActive reference.\n"), 0o644)
	for i := 1; i <= 5; i++ {
		_ = os.WriteFile(filepath.Join(wsDir, "archive", fmt.Sprintf("old-%d.md", i)), []byte(fmt.Sprintf("# Archived %d\nOld archive payload.\n", i)), 0o644)
	}

	// (a) Index 6 files (1 live + 5 archive), then add exclude_paths: ["archive/**"] (>50%!).
	dbPath := filepath.Join(tmp, "memory.db")
	cfg1 := config.Default()
	cfg1.Database.Path = dbPath
	cfg1.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only"}}
	eng1, err := engine.Open(ctx, cfg1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	// Also register an ad-hoc runtime root whose directory will later disappear (#159b).
	goneDir := filepath.Join(tmp, "gone-runtime")
	_ = os.MkdirAll(goneDir, 0o755)
	_ = os.WriteFile(filepath.Join(goneDir, "temp.md"), []byte("# Temp\n"), 0o644)
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootPaths: []string{goneDir}}); err != nil {
		t.Fatal(err)
	}
	_ = eng1.Close()

	// Remove runtime root dir and simulate needs_presaturate = 1 (like post-v4 upgrade).
	_ = os.RemoveAll(goneDir)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES ('needs_presaturate', '1')`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	cfg2 := config.Default()
	cfg2.Database.Path = dbPath
	cfg2.ScanRoots = []config.RootConfig{{
		ID:           "ws",
		Path:         wsDir,
		AccessMode:   "scan_only",
		ExcludePaths: []string{"archive/**"},
	}}
	eng2, err := engine.Open(ctx, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	pres, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if pres.Meta["missing_marked"] != 5 {
		t.Fatalf("#159a: expected all 5 newly-excluded archive rows marked missing despite >50%%, got meta=%+v", pres.Meta)
	}
	// Recall must NOT return excluded archive docs and needs_presaturate must be cleared!
	rec, err := eng2.Recall(ctx, memory.RecallRequest{Query: "Old archive payload", Limit: 5, Actor: "worker-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Targets) != 0 {
		t.Fatalf("#159a: recall still returned excluded archive files: %+v", rec.Targets)
	}
	if rec.Meta != nil && rec.Meta["hint"] != nil {
		t.Fatalf("#159b: needs_presaturate should have cleared despite stale non-config root, got hint=%v", rec.Meta["hint"])
	}
	// Verify recall telemetry is active again (zero-hit recorded for "Old archive payload").
	diag, err := eng2.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if diag.SearchTelemetry == nil || len(diag.SearchTelemetry.ZeroHitQueries) == 0 {
		t.Fatalf("#159b: expected recall telemetry to resume after needs_presaturate cleared, got %+v", diag.SearchTelemetry)
	}
	// #159b: Warning for unavailable non-config root must mention --retire-root.
	warns, _ := pres.Meta["warnings"].([]string)
	foundRetireHint := false
	for _, w := range warns {
		if strings.Contains(w, "--retire-root") {
			foundRetireHint = true
		}
	}
	if !foundRetireHint {
		t.Fatalf("#159b: expected warning mentioning --retire-root for gone runtime root, got warnings=%v", warns)
	}
}

func TestRound5_160_LeftoverMirrorBlockedInDryRunAndWorklist(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	origContent := "# Doc\nline1\n"
	docPath := filepath.Join(wsDir, "docs", "guide.md")
	_ = os.WriteFile(docPath, []byte(origContent), 0o644)

	policyPath := filepath.Join(wsDir, ".sidera-policy.yaml")
	_ = os.WriteFile(policyPath, []byte(`
risk_classes:
  doc_update:
    quorum: 1
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	prop, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-MIRROR-160",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/guide.md",
			Summary:    "update guide",
			BaseSHA:    shaHex(origContent),
			Patch:      "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,3 @@\n # Doc\n line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a killed apply leaving a snapshot mirror whose pre_sha/post_sha
	// match neither the current file on disk nor the current patch body.
	mirrorPath := filepath.Join(storeDir, "snapshots", "P-MIRROR-160--rev1.json")
	_ = os.WriteFile(mirrorPath, []byte(fmt.Sprintf(`{
  "snapshot_id": "snap_leftover_160",
  "proposal_id": "P-MIRROR-160",
  "patch_rev": 1,
  "patch_sha": "deadbeef00000000",
  "root_id": "ws",
  "rel_path": "docs/guide.md",
  "existed": true,
  "pre_sha": "1111111111111111",
  "post_sha": "2222222222222222",
  "pre_content_b64": "IyBEb2MKbGluZTEK",
  "created_at": "2026-12-01T00:00:00Z"
}`)), 0o644)

	// 1. Pinned dry-run MUST report would_status="blocked" with mirror_path (NOT "applied"!).
	dry, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       prop.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		DryRun:           true,
		ExpectedPatchRev: prop.Proposal.PatchRev,
		ExpectedPatchSHA: prop.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#160: dry-run should return structured blocked status instead of err: %v", err)
	}
	if dry.Meta["would_status"] != "blocked" || dry.Meta["mirror_path"] != mirrorPath {
		t.Fatalf("#160: expected would_status='blocked' and mirror_path=%q, got meta=%+v", mirrorPath, dry.Meta)
	}

	// 2. Live apply MUST fail with conflict naming the mirror path.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       prop.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: prop.Proposal.PatchRev,
		ExpectedPatchSHA: prop.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	}); err == nil || !strings.Contains(err.Error(), mirrorPath) {
		t.Fatalf("#160: expected live apply conflict naming mirror path %q, got %v", mirrorPath, err)
	}

	// 3. reflect diagnose MUST mark the proposal awaiting_human with mirror_path!
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.PendingProposals) != 1 || !diag.PendingProposals[0].AwaitingHuman || !strings.Contains(diag.PendingProposals[0].AwaitingHumanReason, mirrorPath) {
		t.Fatalf("#160: expected proposal marked awaiting_human with mirror path %q, got %+v", mirrorPath, diag.PendingProposals)
	}

	// 4. Case where target file ALREADY matches mirror.post_sha, but mirror.patch_sha differs (#148 + #160).
	_ = os.WriteFile(docPath, []byte("# Doc\nline1\nother-change\n"), 0o644)
	postOther := shaHex("# Doc\nline1\nother-change\n")
	_ = os.WriteFile(mirrorPath, []byte(fmt.Sprintf(`{
  "snapshot_id": "snap_leftover_160b",
  "proposal_id": "P-MIRROR-160",
  "patch_rev": 1,
  "patch_sha": "deadbeef99999999",
  "root_id": "ws",
  "rel_path": "docs/guide.md",
  "existed": true,
  "pre_sha": %q,
  "post_sha": %q,
  "pre_content_b64": "IyBEb2MKbGluZTEK",
  "created_at": "2026-12-01T00:00:00Z"
}`, shaHex(origContent), postOther)), 0o644)
	dry2, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       prop.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		DryRun:           true,
		ExpectedPatchRev: prop.Proposal.PatchRev,
		ExpectedPatchSHA: prop.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	})
	if err != nil || dry2.Meta["would_status"] != "blocked" || dry2.Meta["mirror_path"] != mirrorPath {
		t.Fatalf("#160: expected patch_sha-mismatched mirror dry-run blocked with mirror_path, got err=%v meta=%+v", err, dry2.Meta)
	}
}

func TestRound5_161_FuzzyRequiresExpectedPostSHAAndBlocksInterleavedEdit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	docPath := filepath.Join(wsDir, "docs", "guide.md")
	orig := "# Guide\n\nline 1\nline 2\nline 3\nline 4\nline 5\n"
	_ = os.WriteFile(docPath, []byte(orig), 0o644)

	policyPath := filepath.Join(wsDir, ".sidera-policy.yaml")
	_ = os.WriteFile(policyPath, []byte(`
risk_classes:
  doc_update:
    quorum: 1
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	prop, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/guide.md",
			Summary:    "update line 4",
			BaseSHA:    shaHex(orig),
			Patch:      "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -3,5 +3,5 @@\n line 1\n line 2\n line 3\n-line 4\n+line 4 updated\n line 5\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Diverge file once and preview via --allow-fuzzy --dry-run.
	_ = os.WriteFile(docPath, []byte("# Guide\n\nHEADER A\nline 1\nline 2\nline 3\nline 4\nline 5\n"), 0o644)
	dry1, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, AllowFuzzy: true, DryRun: true,
		ExpectedPatchRev: prop.Proposal.PatchRev, ExpectedPatchSHA: prop.Proposal.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	previewSHA1, _ := dry1.Meta["preview_post_sha"].(string)
	if previewSHA1 == "" {
		t.Fatalf("#161: expected preview_post_sha from fuzzy dry-run, got %+v", dry1.Meta)
	}

	// 1. Live apply with AllowFuzzy=true and NO ExpectedPostSHA MUST be refused.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, AllowFuzzy: true,
		ExpectedPatchRev: prop.Proposal.PatchRev, ExpectedPatchSHA: prop.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#161: expected AllowFuzzy live apply without ExpectedPostSHA to be refused")
	}

	// 2. Interleaved external edit BEFORE live apply -> stale previewSHA1 MUST be rejected
	//    and the error must NOT leak the unseen new post_sha!
	interleaved := "# Guide\n\nHEADER B (UNSEEN EDIT)\nline 1\nline 2\nline 3\nline 4\nline 5\n"
	_ = os.WriteFile(docPath, []byte(interleaved), 0o644)
	unseenMergedSHA := shaHex("# Guide\n\nHEADER B (UNSEEN EDIT)\nline 1\nline 2\nline 3\nline 4 updated\nline 5\n")
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, AllowFuzzy: true,
		ExpectedPatchRev: prop.Proposal.PatchRev, ExpectedPatchSHA: prop.Proposal.PatchSHA,
		ExpectedPostSHA: previewSHA1, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#161: expected stale preview_post_sha to be rejected after interleaved edit")
	} else if strings.Contains(err.Error(), unseenMergedSHA) {
		t.Fatalf("#161: mismatch error leaked unseen merged post_sha: %v", err)
	}

	// 3. Re-preview and pass the fresh preview_post_sha -> live apply succeeds!
	dry2, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, AllowFuzzy: true, DryRun: true,
		ExpectedPatchRev: prop.Proposal.PatchRev, ExpectedPatchSHA: prop.Proposal.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	previewSHA2, _ := dry2.Meta["preview_post_sha"].(string)
	if previewSHA2 != unseenMergedSHA {
		t.Fatalf("#161: preview_post_sha=%q want %q", previewSHA2, unseenMergedSHA)
	}
	res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: prop.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, AllowFuzzy: true,
		ExpectedPatchRev: prop.Proposal.PatchRev, ExpectedPatchSHA: prop.Proposal.PatchSHA,
		ExpectedPostSHA: previewSHA2, Actor: "guardian-agent",
	})
	if err != nil || res.Status != "applied" {
		t.Fatalf("#161: expected fuzzy apply with fresh preview_post_sha to succeed, got err=%v res=%+v", err, res)
	}
}
