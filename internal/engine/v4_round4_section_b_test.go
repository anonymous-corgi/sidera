package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound4_135_SubfolderPresaturatePrefixCrawlAndRetireRoot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "kb")
	subDir := filepath.Join(rootDir, "skills", "demo")
	otherDir := filepath.Join(rootDir, "docs")
	_ = os.MkdirAll(subDir, 0o755)
	_ = os.MkdirAll(otherDir, 0o755)
	_ = os.WriteFile(filepath.Join(subDir, "SKILL.md"), []byte("# Demo Skill\nline1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(otherDir, "guide.md"), []byte("# Guide\nline1\n"), 0o644)

	polPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(polPath, []byte("risk_classes:\n  t1:\n    max_diff_lines: 100\npath_rules:\n  - glob: \"skills/**\"\n    risk_class: t1\n  - glob: \"docs/**\"\n    risk_class: t1\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{ID: "kb", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: polPath}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// Archive skills/demo/SKILL.md so we verify subfolder presaturate does NOT duplicate/resurrect it!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "kb", RelPath: "skills/demo/SKILL.md", Actor: "guardian-agent", CanonicalStatus: "archived",
	}); err != nil {
		t.Fatal(err)
	}

	// #135: Presaturate a subfolder inside configured root "kb" -> MUST crawl as prefix of "kb"
	// (no duplicate root, no mark-missing on docs/guide.md, and propose/resolve still allowed!).
	subResp, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:      "presaturate",
		RootPaths: []string{subDir},
	})
	if err != nil {
		t.Fatalf("subfolder presaturate failed: %v", err)
	}
	if subResp.IndexedCount != 1 || subResp.Targets[0].RootID != "kb" {
		t.Fatalf("#135: expected subfolder presaturate to reuse root 'kb', got %+v", subResp.Targets)
	}
	catRoots, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "roots"})
	if len(catRoots.ScanRoots) != 0 || len(catRoots.WriteRoots) != 1 {
		t.Fatalf("#135: subfolder presaturate created duplicate nested root! scan=%+v write=%+v", catRoots.ScanRoots, catRoots.WriteRoots)
	}
	// docs/guide.md must still be active (not marked missing by subfolder crawl)!
	catTargets, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	foundGuide := false
	for _, tgt := range catTargets.Targets {
		if tgt.TargetKey == "kb:docs/guide.md" && tgt.Status == "active" {
			foundGuide = true
		}
	}
	if !foundGuide {
		t.Fatalf("#135: subfolder presaturate wrongly marked sibling docs/guide.md missing!")
	}

	// Propose + resolve under skills/demo/SKILL.md through root "kb" still works!
	p, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", RiskClass: "t1", Scope: "skills",
			TargetRef: "kb:skills/demo/SKILL.md", BaseSHA: shaHex("# Demo Skill\nline1\n"), Summary: "add line",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,3 @@\n # Demo Skill\n line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatalf("#135: propose under subfolder failed: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: p.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: p.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil {
		t.Fatalf("#135: resolve under subfolder failed: %v", err)
	}

	// #135: retire_root disables a runtime root cleanly and refuses config roots.
	extraDir := filepath.Join(tmp, "extra")
	_ = os.MkdirAll(extraDir, 0o755)
	_ = os.WriteFile(filepath.Join(extraDir, "x.md"), []byte("# X\n"), 0o644)
	extReg, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootPaths: []string{extraDir}})
	if err != nil || len(extReg.Targets) != 1 {
		t.Fatalf("presaturate extra dir failed: %v", err)
	}
	extRootID := extReg.Targets[0].RootID
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "retire_root", RootID: "kb", Actor: "guardian-agent"}); err == nil {
		t.Fatalf("#135: expected retire_root to refuse config-origin root 'kb'")
	}
	retResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "retire_root", RootID: extRootID, Actor: "guardian-agent"})
	if err != nil || retResp.Root == nil || retResp.Root.Status != "disabled" {
		t.Fatalf("#135: retire_root on runtime root failed: err=%v resp=%+v", err, retResp)
	}
}

func TestRound4_136_137_138_WorkerActorWarningDryRunWhileLiveApplyOffAndPolicyBlockerReason(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootDir, "other"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "ok.md"), []byte("# OK\nline1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "other", "unlisted.md"), []byte("# Unlisted\nline1\n"), 0o644)

	polPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(polPath, []byte("risk_classes:\n  t1:\n    max_diff_lines: 100\npath_rules:\n  - glob: \"docs/**\"\n    risk_class: t1\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.GuardianLiveApply = false // #137!
	// Intentionally leave Governance.HumanActors EMPTY to test #136 ConfigWarnings!
	cfg.WriteRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: polPath}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// #136: Startup/ConfigWarnings flags guardian root without governance.human_actors!
	if warns := eng.ConfigWarnings(ctx); len(warns) == 0 || !strings.Contains(warns[0], "governance.human_actors") {
		t.Fatalf("#136: expected ConfigWarnings to mention governance.human_actors, got %v", warns)
	}

	// #136: Adapter-default actor ("mcp") proposing on guardian root receives Meta["warning"]!
	pDef, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "mcp",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-136-DEF", Kind: "file_patch", ChangeKind: "modify", RiskClass: "t1", Scope: "docs",
			TargetRef: "ws:docs/ok.md", BaseSHA: shaHex("# OK\nline1\n"), Summary: "default actor warn",
			Patch: "--- a/docs/ok.md\n+++ b/docs/ok.md\n@@ -1,2 +1,3 @@\n # OK\n line1\n+from mcp\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := pDef.Meta["warning"].(string); !strings.Contains(w, "governance.human_actors") {
		t.Fatalf("#136: expected Meta.warning for adapter-default proposer on guardian root, got %+v", pDef.Meta)
	}

	// #137: With guardian_live_apply=false, dry_run=true on a valid worker proposal SUCCEEDS!
	pWorker, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-137-DRY", Kind: "file_patch", ChangeKind: "modify", RiskClass: "t1", Scope: "docs",
			TargetRef: "ws:docs/ok.md", BaseSHA: shaHex("# OK\nline1\n"), Summary: "worker dry run",
			Patch: "--- a/docs/ok.md\n+++ b/docs/ok.md\n@@ -1,2 +1,3 @@\n # OK\n line1\n+dry run line\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dryResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-137-DRY", Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pWorker.Proposal.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil || dryResp.Status != "dry_run" || dryResp.Meta["live_apply_blocked"] != true {
		t.Fatalf("#137: expected dry_run to succeed while guardian_live_apply=false, got err=%v resp=%+v", err, dryResp)
	}
	// Non-dry-run live apply is still refused cleanly.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-137-DRY", Decision: "approve", ApplyWrite: true, DryRun: false,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pWorker.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#137: expected live apply to still be refused when guardian_live_apply=false")
	}

	// #138: Migrated proposal with unknown risk_class AND unattributed author MUST report
	// the real policy blocker (not just 'unattributed proposal author') in diagnose!
	// Plant a legacy migrated proposal directly in SQLite (simulating pre-migration quorum proposal).
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "cli",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-138-POL", Kind: "file_patch", ChangeKind: "modify", RiskClass: "t1", Scope: "docs",
			TargetRef: "ws:docs/ok.md", BaseSHA: shaHex("# OK\nline1\n"), Summary: "migrated",
			Patch: "--- a/docs/ok.md\n+++ b/docs/ok.md\n@@ -1,2 +1,3 @@\n # OK\n line1\n+mig\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Overwrite policy_file so docs/ok.md has unknown risk_class "t1" -> policy blocks BOTH human & guardian!
	_ = os.WriteFile(polPath, []byte("risk_classes:\n  tier1_doc:\n    max_diff_lines: 100\npath_rules:\n  - glob: \"docs/**\"\n    risk_class: tier1_doc\n"), 0o644)
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals"}})
	if err != nil {
		t.Fatal(err)
	}
	found138 := false
	for _, pp := range diag.PendingProposals {
		if pp.ProposalID == "P-138-POL" {
			found138 = true
			if !strings.Contains(pp.AwaitingHumanReason, "blocked by guardian policy") {
				t.Fatalf("#138: expected real policy blocker in AwaitingHumanReason, got %q", pp.AwaitingHumanReason)
			}
		}
	}
	if !found138 {
		t.Fatalf("#138: P-138-POL not found in diagnose pending_proposals")
	}
}
