package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func testSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestSectionA97_InvertedActorDefaultAndHumanReviewGate(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	hrDir := filepath.Join(tmp, "hr")
	_ = os.MkdirAll(filepath.Join(rootDir, "skills/demo"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootDir, "rules"), 0o755)
	_ = os.MkdirAll(hrDir, 0o755)

	skillContent := "# Demo\nline1\n"
	ruleContent := "# Rule\nline1\n"
	hrContent := "# HR\nline1\n"
	_ = os.WriteFile(filepath.Join(rootDir, "skills/demo/SKILL.md"), []byte(skillContent), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "rules/core.md"), []byte(ruleContent), 0o644)
	_ = os.WriteFile(filepath.Join(hrDir, "note.md"), []byte(hrContent), 0o644)

	policyPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(policyPath, []byte(`
risk_classes:
  tier1:
    max_diff_lines: 100
path_rules:
  - glob: "skills/**"
    risk_class: tier1
  - glob: "rules/**"
    protected: true
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.GuardianLiveApply = false
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{
		{ID: "ws", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: policyPath},
		{ID: "hr", Path: hrDir, AccessMode: "read_write", PromotionPolicy: "human_review"},
	}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Propose a Tier-1 skill edit and a Tier-2 rule edit as worker-1.
	pSkill, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: testSHA256(skillContent), Summary: "edit skill", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pRule, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:rules/core.md",
			BaseSHA: testSHA256(ruleContent), Summary: "edit rule", Rationale: "r",
			Patch: "--- a/rules/core.md\n+++ b/rules/core.md\n@@ -1,2 +1,2 @@\n # Rule\n-line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// #97a: Empty actor, "cli", "Guardian Agent", "sidera-guardian" MUST ALL get guardian rules (blocked by live_apply=false & Tier 2, no --allow-protected hint!).
	for _, actor := range []string{"", "cli", "mcp", "Guardian Agent", "sidera-guardian"} {
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: pSkill.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: pSkill.Proposal.PatchRev, ExpectedPatchSHA: pSkill.Proposal.PatchSHA,
			Actor: actor,
		}); err == nil {
			t.Fatalf("#97a: expected actor %q to be blocked when guardian_live_apply=false", actor)
		}
		errRule := func() error {
			_, e := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: pRule.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
				ExpectedPatchRev: pRule.Proposal.PatchRev, ExpectedPatchSHA: pRule.Proposal.PatchSHA,
				AllowProtected: false, Actor: actor,
			})
			return e
		}()
		if errRule == nil || strings.Contains(errRule.Error(), "--allow-protected") {
			t.Fatalf("#97a: expected non-human actor %q refused without --allow-protected hint, got %v", actor, errRule)
		}
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: pRule.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: pRule.Proposal.PatchRev, ExpectedPatchSHA: pRule.Proposal.PatchSHA,
			AllowProtected: true, Actor: actor,
		}); err == nil {
			t.Fatalf("#97a: expected non-human actor %q with AllowProtected=true refused on Tier 2", actor)
		}
	}

	// #97c + #236 (Decision 9): Curation still refuses empty / adapter-default actors ("cli", "mcp"),
	// while named worker actors are permitted (tracked in curation_history).
	for _, bad := range []string{"", "cli", "mcp"} {
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{
			Mode: "upsert_target", RootID: "ws", RelPath: "skills/demo/SKILL.md",
			CanonicalStatus: "archived", Actor: bad,
		}); err == nil {
			t.Fatalf("#97c: expected curate to refuse default actor %q", bad)
		}
	}

	// #97d: human_review root refuses guardian-agent and default actors; allows configured human alice-op.
	pHR, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "hr:note.md",
			BaseSHA: testSHA256(hrContent), Summary: "edit hr", Rationale: "r",
			Patch: "--- a/note.md\n+++ b/note.md\n@@ -1,2 +1,2 @@\n # HR\n-line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "cli", "mcp", "guardian-agent", "other-user"} {
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: pHR.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, Actor: bad,
		}); err == nil {
			t.Fatalf("#97d: expected human_review root to refuse actor %q", bad)
		}
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pHR.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, Actor: "alice-op",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#97d: expected configured human alice-op to apply on human_review root, got err=%v res=%+v", err, res)
	}
}

func TestSectionA98_99_100_101_102_103_GuardianHardening(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(rootDir, "skills/demo"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootDir, "rules"), 0o755)

	origSkill := "# Demo\nline1\nline2\nline3\n"
	origRule := "# Rule\nline1\n"
	_ = os.WriteFile(filepath.Join(rootDir, "skills/demo/SKILL.md"), []byte(origSkill), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "rules/core.md"), []byte(origRule), 0o644)

	// Policy deliberately omits a "delete" risk_class to test #103!
	policyPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(policyPath, []byte(`
risk_classes:
  tier1:
    max_diff_lines: 100
path_rules:
  - glob: "skills/**"
    risk_class: tier1
  - glob: "rules/**"
    protected: true
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{
		{ID: "ws", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: policyPath},
	}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// #102: Invalid base_sha format rejected at propose time.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: "not-a-valid-sha256", Summary: "bad sha", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+lineX\n",
		},
	}); err == nil {
		t.Fatalf("#102: expected invalid base_sha format rejected at propose time")
	}

	// #233 (Decision 9): Adapter-default author ("cli") proposals CAN be approved
	// by maintenance/guardian without blocking (previewed cleanly via dry-run).
	pDefaultAuthor, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "cli",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: testSHA256(origSkill), Summary: "default author", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+lineX\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dryDef, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pDefaultAuthor.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: pDefaultAuthor.Proposal.PatchRev, ExpectedPatchSHA: pDefaultAuthor.Proposal.PatchSHA,
		Actor: "guardian-agent",
	}); err != nil || dryDef.Status != "dry_run" {
		t.Fatalf("#233: expected guardian dry-run approve on default author 'cli' to succeed, got err=%v res=%+v", err, dryDef)
	}

	// #98b: Guardian revises worker's patch with SUPERSEDE -> cannot approve its own revision!
	pWorker, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Mode: "force", Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: testSHA256(origSkill), Summary: "worker edit", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+line1-w\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pSup, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "guardian-agent",
		Proposal: &memory.ProposalDraft{
			Decision: "SUPERSEDE", TargetProposalID: pWorker.Proposal.ProposalID,
			Summary: "guardian tweak",
			Patch:   "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+line1-g\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pSup.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pSup.Proposal.PatchRev, ExpectedPatchSHA: pSup.Proposal.PatchSHA,
		Actor: "guardian-agent",
	}); err == nil || !strings.Contains(err.Error(), "self-approval") {
		t.Fatalf("#98b: expected self-approval blocked after guardian SUPERSEDE, got %v", err)
	}

	// #99a & #99b & #99c: Rev/SHA pinning, Markdown body tampering invalidation, and reject from approved!
	pPin, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-2",
		Proposal: &memory.ProposalDraft{
			Mode: "force", Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: testSHA256(origSkill), Summary: "pin test", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+line1-pin\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rev1 := pPin.Proposal.PatchRev
	sha1 := pPin.Proposal.PatchSHA
	// Worker supersedes to rev 2 after guardian read rev 1.
	pPin2, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-2",
		Proposal: &memory.ProposalDraft{
			Decision: "SUPERSEDE", TargetProposalID: pPin.Proposal.ProposalID,
			Summary: "pin rev2",
			Patch:   "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -1,2 +1,2 @@\n # Demo\n-line1\n+line1-rev2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Approving with stale rev1/sha1 MUST fail!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPin.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: rev1, ExpectedPatchSHA: sha1, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#99a: expected stale rev1/sha1 approval to fail after SUPERSEDE")
	}

	// #101: DryRun in single mode MUST NOT write file or mutate status!
	dryRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPin2.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: pPin2.Proposal.PatchRev, ExpectedPatchSHA: pPin2.Proposal.PatchSHA,
		Actor: "guardian-agent",
	})
	if err != nil || dryRes.Status != "dry_run" || !dryRes.DryRun {
		t.Fatalf("#101: expected dry_run status, got err=%v res=%+v", err, dryRes)
	}
	if b, _ := os.ReadFile(filepath.Join(rootDir, "skills/demo/SKILL.md")); string(b) != origSkill {
		t.Fatalf("#101: dry_run modified target file!")
	}

	// Non-writing approve -> tamper Markdown body (same rev, keeping stale frontmatter patch_sha) -> apply MUST refuse!
	appRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPin2.Proposal.ProposalID, Decision: "approve", ApplyWrite: false,
		ExpectedPatchRev: pPin2.Proposal.PatchRev, ExpectedPatchSHA: pPin2.Proposal.PatchSHA,
		Actor: "guardian-agent",
	})
	if err != nil || appRes.Status != "approved" {
		t.Fatalf("non-writing approve failed: err=%v res=%+v", err, appRes)
	}
	mdPath := filepath.Join(storeDir, "proposals", pPin2.Proposal.ProposalID+".md")
	mdRaw, _ := os.ReadFile(mdPath)
	tampered := strings.Replace(string(mdRaw), "+line1-rev2", "+line1-TAMPERED", 1)
	_ = os.WriteFile(mdPath, []byte(tampered), 0o644)
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPin2.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pPin2.Proposal.PatchRev, ExpectedPatchSHA: pPin2.Proposal.PatchSHA,
		Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#99b: expected tampered Markdown body to invalidate approval and fail sha pin")
	}
	// Restore clean Markdown (which carries valid approved_patch_rev & approved_patch_sha),
	// and verify #99c: reject directly from approved works!
	_ = os.WriteFile(mdPath, mdRaw, 0o644)
	rejRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPin2.Proposal.ProposalID, Decision: "reject", Actor: "guardian-agent", Reason: "changed mind",
	})
	if err != nil || rejRes.Status != "rejected" {
		t.Fatalf("#99c: expected reject from approved to succeed, got err=%v res=%+v", err, rejRes)
	}

	// #238 (Decision 9): Delete on an open guardian path without an explicit
	// delete: human_only policy rule is permitted for guardian (dry-run succeeds),
	// whereas delete on a protected path (rules/core.md) remains human-only!
	pDel, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-3",
		Proposal: &memory.ProposalDraft{
			Mode: "force", Kind: "file_patch", ChangeKind: "delete", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: testSHA256(origSkill), Summary: "delete skill", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ /dev/null\n@@ -1,4 +0,0 @@\n-# Demo\n-line1\n-line2\n-line3\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dryDel, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pDel.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: pDel.Proposal.PatchRev, ExpectedPatchSHA: pDel.Proposal.PatchSHA,
		Actor: "guardian-agent",
	}); err != nil || dryDel.Status != "dry_run" {
		t.Fatalf("#238: expected guardian dry-run delete on non-protected path without delete:human_only to succeed, got err=%v res=%+v", err, dryDel)
	}
	pDelProt, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-3",
		Proposal: &memory.ProposalDraft{
			Mode: "force", Kind: "file_patch", ChangeKind: "delete", TargetRef: "ws:rules/core.md",
			BaseSHA: testSHA256(origRule), Summary: "delete protected rule", Rationale: "r",
			Patch: "--- a/rules/core.md\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-# Rule\n-line1\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pDelProt.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pDelProt.Proposal.PatchRev, ExpectedPatchSHA: pDelProt.Proposal.PatchSHA,
		Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#238: expected guardian delete on protected path rules/core.md to remain hard-blocked")
	}

	// #100: Human approves & applies Tier-2 rule change -> guardian MUST NOT be able to revert it!
	pRule, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-4",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:rules/core.md",
			BaseSHA: testSHA256(origRule), Summary: "human rule update", Rationale: "r",
			Patch: "--- a/rules/core.md\n+++ b/rules/core.md\n@@ -1,2 +1,2 @@\n # Rule\n-line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pRule.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pRule.Proposal.PatchRev, ExpectedPatchSHA: pRule.Proposal.PatchSHA,
		AllowProtected: true, Actor: "alice-op",
	}); err != nil {
		t.Fatalf("human apply rule: %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pRule.Proposal.ProposalID, Decision: "revert", Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#100: expected guardian revert of human-applied Tier-2 file to be refused")
	}

	// #102: Strict base_sha on guardian root blocks silent fuzzy apply unless AllowFuzzy=true.
	pStaleBase, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-5",
		Proposal: &memory.ProposalDraft{
			Mode: "force", Kind: "file_patch", ChangeKind: "modify", TargetRef: "ws:skills/demo/SKILL.md",
			BaseSHA: testSHA256(origSkill), Summary: "edit line3", Rationale: "r",
			Patch: "--- a/skills/demo/SKILL.md\n+++ b/skills/demo/SKILL.md\n@@ -2,3 +2,3 @@\n line1\n line2\n-line3\n+line3-new\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mutate top of file externally (context around line3 still matches -> fuzzy would have silently merged before!).
	_ = os.WriteFile(filepath.Join(rootDir, "skills/demo/SKILL.md"), []byte("# Demo Updated\nline1\nline2\nline3\n"), 0o644)
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pStaleBase.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pStaleBase.Proposal.PatchRev, ExpectedPatchSHA: pStaleBase.Proposal.PatchSHA,
		Actor: "guardian-agent",
	}); err == nil || !strings.Contains(err.Error(), "needs rebase") {
		t.Fatalf("#102: expected strict base_sha mismatch to return needs_rebase on guardian root, got %v", err)
	}
	// #161: AllowFuzzy=true without ExpectedPostSHA is refused on live apply;
	// dry-run preview_post_sha binds live apply to the reviewed merged output.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pStaleBase.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pStaleBase.Proposal.PatchRev, ExpectedPatchSHA: pStaleBase.Proposal.PatchSHA,
		AllowFuzzy: true, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("#161: expected AllowFuzzy live apply without ExpectedPostSHA to be refused")
	}
	fuzzyDry, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pStaleBase.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: pStaleBase.Proposal.PatchRev, ExpectedPatchSHA: pStaleBase.Proposal.PatchSHA,
		AllowFuzzy: true, Actor: "guardian-agent",
	})
	if err != nil || fuzzyDry.Meta["preview_post_sha"] == nil {
		t.Fatalf("#102/#161: expected fuzzy dry-run preview_post_sha, got err=%v meta=%+v", err, fuzzyDry.Meta)
	}
	fuzzyRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pStaleBase.Proposal.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pStaleBase.Proposal.PatchRev, ExpectedPatchSHA: pStaleBase.Proposal.PatchSHA,
		ExpectedPostSHA: fuzzyDry.Meta["preview_post_sha"].(string),
		AllowFuzzy: true, Actor: "guardian-agent",
	})
	if err != nil || fuzzyRes.Status != "applied" || fuzzyRes.Meta["fuzzy_applied"] != true {
		t.Fatalf("#102: expected explicit AllowFuzzy apply with fuzzy_applied=true, got err=%v res=%+v", err, fuzzyRes)
	}
}

func TestSectionA104_RootBoundaryHoles(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	outerDir := filepath.Join(tmp, "outer")
	innerDir := filepath.Join(outerDir, "inner")
	_ = os.MkdirAll(filepath.Join(innerDir, "projects/sub"), 0o755)
	_ = os.WriteFile(filepath.Join(innerDir, "projects/sub/code.md"), []byte("# Code\nline1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(innerDir, "ok.md"), []byte("# OK\nline1\n"), 0o644)

	policyPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(policyPath, []byte(`
risk_classes:
  tier1:
    max_diff_lines: 100
path_rules:
  - glob: "**"
    risk_class: tier1
`), 0o644)

	// #104a: Overlapping writable roots rejected at startup!
	overlapCfg := config.Default()
	overlapCfg.Database.Path = filepath.Join(tmp, "overlap.db")
	overlapCfg.WriteRoots = []config.RootConfig{
		{ID: "outer", Path: outerDir, AccessMode: "read_write", PromotionPolicy: "human_review"},
		{ID: "inner", Path: innerDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: policyPath},
	}
	if eng, err := engine.Open(ctx, overlapCfg); err == nil {
		_ = eng.Close()
		t.Fatalf("#104a: expected overlapping writable roots to be rejected at startup")
	}

	// #104d: exclude_paths: ["projects/*"] walls writes below projects/sub/code.md!
	cfgPath := filepath.Join(tmp, "memory.yaml")
	dbPath := filepath.Join(tmp, "main.db")
	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.LoadedFrom = cfgPath
	cfg.Lifecycle.GuardianLiveApply = false
	cfg.WriteRoots = []config.RootConfig{
		{
			ID: "inner", Path: innerDir, AccessMode: "read_write",
			PromotionPolicy: "guardian", PolicyFile: policyPath,
			ExcludePaths: []string{"projects/*"},
		},
	}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "inner:projects/sub/code.md",
			BaseSHA: testSHA256("# Code\nline1\n"), Summary: "bypass excl", Rationale: "r",
			Patch: "--- a/projects/sub/code.md\n+++ b/projects/sub/code.md\n@@ -1,2 +1,2 @@\n # Code\n-line1\n+hacked\n",
		},
	}); err == nil {
		t.Fatalf("#104d: expected exclude_paths ['projects/*'] to wall nested path projects/sub/code.md")
	}

	// #104c: Discover(presaturate) on existing guardian root MUST NOT downgrade its policy to human_review!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:       "presaturate",
		RootPaths:  []string{innerDir},
		AccessMode: "read_write",
	}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "roots"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.WriteRoots) != 1 || cat.WriteRoots[0].PromotionPolicy != "guardian" {
		t.Fatalf("#104c: presaturate clobbered guardian root policy: %+v", cat.WriteRoots)
	}
	_ = eng.Close()

	// #104b: Removing root from memory.yaml disables it so it is no longer writable!
	cfgRemoved := config.Default()
	cfgRemoved.Database.Path = dbPath
	cfgRemoved.LoadedFrom = cfgPath
	cfgRemoved.WriteRoots = []config.RootConfig{}
	eng2, err := engine.Open(ctx, cfgRemoved)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	if _, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", TargetRef: "inner:ok.md",
			BaseSHA: testSHA256("# OK\nline1\n"), Summary: "removed root", Rationale: "r",
			Patch: "--- a/ok.md\n+++ b/ok.md\n@@ -1,2 +1,2 @@\n # OK\n-line1\n+hacked\n",
		},
	}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("#104b: expected removed config root to be disabled and reject proposals, got %v", err)
	}
}


func TestRound4_133_PinRefusalNeverLeaksCurrentRevOrSHA(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	docPath := filepath.Join(rootDir, "docs", "note.md")
	orig := "# Note\nline1\n"
	_ = os.WriteFile(docPath, []byte(orig), 0o644)

	polPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(polPath, []byte("risk_classes:\n  t1:\n    max_diff_lines: 100\npath_rules:\n  - glob: \"docs/**\"\n    risk_class: t1\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: polPath}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	p1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-133", Kind: "file_patch", ChangeKind: "modify", RiskClass: "t1",
			Scope: "docs", TargetRef: "ws:docs/note.md", BaseSHA: shaHex(orig), Summary: "rev1",
			Patch: "--- a/docs/note.md\n+++ b/docs/note.md\n@@ -1,2 +1,3 @@\n # Note\n line1\n+rev1\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision: "SUPERSEDE", TargetProposalID: "P-133", Kind: "file_patch", ChangeKind: "modify", RiskClass: "t1",
			Summary: "rev2", BaseSHA: shaHex(orig),
			Patch: "--- a/docs/note.md\n+++ b/docs/note.md\n@@ -1,2 +1,3 @@\n # Note\n line1\n+UNREVIEWED rev2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rev2SHA := p2.Proposal.PatchSHA
	if rev2SHA == "" || rev2SHA == p1.Proposal.PatchSHA {
		t.Fatalf("expected distinct rev2 patch_sha")
	}

	// 1. Missing --rev must NOT print rev 2 or rev2SHA.
	_, err = eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-133", Decision: "approve", ApplyWrite: true, Actor: "guardian-agent"})
	if err == nil || strings.Contains(err.Error(), rev2SHA) || strings.Contains(err.Error(), "rev=2") {
		t.Fatalf("#133: missing --rev leaked current rev/sha: %v", err)
	}
	// 2. Missing --patch-sha must NOT print rev2SHA.
	_, err = eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-133", Decision: "approve", ApplyWrite: true, Actor: "guardian-agent", ExpectedPatchRev: 2})
	if err == nil || strings.Contains(err.Error(), rev2SHA) {
		t.Fatalf("#133: missing --patch-sha leaked current sha: %v", err)
	}
	// 3. Stale rev 1 pin must NOT print rev 2 or rev2SHA.
	_, err = eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-133", Decision: "approve", ApplyWrite: true, Actor: "guardian-agent", ExpectedPatchRev: 1, ExpectedPatchSHA: p1.Proposal.PatchSHA})
	if err == nil || strings.Contains(err.Error(), rev2SHA) || strings.Contains(err.Error(), "current rev 2") {
		t.Fatalf("#133: rev mismatch leaked current rev/sha: %v", err)
	}
	// 4. Stale sha pin at rev 2 must NOT print rev2SHA.
	_, err = eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-133", Decision: "approve", ApplyWrite: true, Actor: "guardian-agent", ExpectedPatchRev: 2, ExpectedPatchSHA: p1.Proposal.PatchSHA})
	if err == nil || strings.Contains(err.Error(), rev2SHA) {
		t.Fatalf("#133: sha mismatch leaked current body sha: %v", err)
	}
}

func TestRound4_97d_HumanReviewWithoutGovernanceRefusesAgentNames(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	hrDir := filepath.Join(tmp, "hr")
	_ = os.MkdirAll(hrDir, 0o755)
	_ = os.WriteFile(filepath.Join(hrDir, "doc.md"), []byte("# Doc\nline1\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	// Intentionally NO cfg.Governance.HumanActors configured (#97d)!
	cfg.WriteRoots = []config.RootConfig{{ID: "hr", Path: hrDir, AccessMode: "read_write", PromotionPolicy: "human_review"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	p, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "hr", TargetRef: "hr:doc.md",
			Summary: "edit", BaseSHA: shaHex("# Doc\nline1\n"),
			Patch: "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"Guardian Agent", "sidera-guardian", "worker-1", "cli", "mcp", "", "human"} {
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: p.Proposal.ProposalID, Decision: "approve", ApplyWrite: true, Actor: bad,
		}); err == nil || !strings.Contains(err.Error(), "governance.human_actors") {
			t.Fatalf("#97d/#155b: human_review without governance block should refuse actor %q and name governance.human_actors, got err=%v", bad, err)
		}
	}
	// #155b: Startup/ConfigWarnings must warn for human_review root without governance.human_actors too.
	if warns := eng.ConfigWarnings(ctx); len(warns) == 0 || !strings.Contains(warns[0], "governance.human_actors") {
		t.Fatalf("#155b: expected ConfigWarnings to mention governance.human_actors for human_review root, got %v", warns)
	}
}
