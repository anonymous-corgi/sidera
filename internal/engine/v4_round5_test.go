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
