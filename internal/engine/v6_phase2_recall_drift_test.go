package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// TestPhase2_216_SelfRemovedFilesNotReportedMissing verifies #216:
// - An applied delete proposal does not leave the file reported as missing on either machine.
// - A reverted add proposal does not leave the file reported as missing on either machine.
// - A file deleted manually outside Sidera is still reported as missing.
func TestPhase2_216_SelfRemovedFilesNotReportedMissing(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	policyYAML := `max_diff_lines_default: 200
risk_classes:
  doc:
    max_diff_lines: 100
  delete:
    human_only: true
    max_diff_lines: 5000
change_kind_floors:
  delete: delete
path_rules:
  - glob: "docs/**"
    risk_class: doc
`
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)
	delContent := "# To Delete\nbye\n"
	manualContent := "# Manual Delete\nkeep\n"
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "del.md"), []byte(delContent), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "manual.md"), []byte(manualContent), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	engA, err := Open(ctx, makeCfg("a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engB, err := Open(ctx, makeCfg("b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()

	// Both machines index initial root.
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// Case 1: Machine A applies an ADD, Machine B syncs it, then Machine A reverts the ADD.
	addPatch := "--- /dev/null\n+++ b/docs/temp-add.md\n@@ -0,0 +1,2 @@\n+# Temp Added\n+ephemeral fact\n"
	pAdd, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-216-ADD", Kind: "file_patch", ChangeKind: "add", RiskClass: "doc",
			Scope: "docs", TargetRef: "ws:docs/temp-add.md", Summary: "add temp doc", Patch: addPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-216-ADD", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pAdd.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil {
		t.Fatal(err)
	}
	// Machine B syncs -> now indexes temp-add.md.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-2"}); err != nil {
		t.Fatal(err)
	}
	// Machine A reverts the ADD -> file is removed from disk.
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-216-ADD", Decision: "revert", Actor: "guardian-agent", Reason: "undo add",
	}); err != nil {
		t.Fatal(err)
	}
	// Machine B syncs -> removes temp-add.md from its index too.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-2"}); err != nil {
		t.Fatal(err)
	}

	// Case 2: Machine A applies a DELETE (human-approved).
	delPatch := "--- a/docs/del.md\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-# To Delete\n-bye\n"
	pDel, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-216-DEL", Kind: "file_patch", ChangeKind: "delete", RiskClass: "delete",
			Scope: "docs", TargetRef: "ws:docs/del.md", BaseSHA: testSHA256(delContent),
			Summary: "delete doc", Patch: delPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-216-DEL", Decision: "approve", AllowProtected: true, ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pDel.Proposal.PatchSHA, Actor: "alice-op",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-2"}); err != nil {
		t.Fatal(err)
	}

	// Neither Machine A nor Machine B should report any drift!
	for name, eng := range map[string]*CoreEngine{"A": engA, "B": engB} {
		dr, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true, Actor: "guardian-agent"})
		if err != nil {
			t.Fatalf("check_drift %s: %v", name, err)
		}
		if dr.DriftedCount != 0 {
			t.Fatalf("#216: machine %s expected 0 drift after Sidera delete + revert-add, got %d: %+v", name, dr.DriftedCount, dr.Drift)
		}
	}

	// Case 3: Deleting manual.md outside Sidera MUST still be reported as missing!
	_ = os.Remove(filepath.Join(wsDir, "docs", "manual.md"))
	drA, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if drA.DriftedCount != 1 || drA.Drift[0].Kind != "missing" || drA.Drift[0].RelPath != "docs/manual.md" {
		t.Fatalf("#216: expected manual delete to be reported as missing, got %+v", drA.Drift)
	}
}

// TestPhase2_211_CrossMachineRecallAndDriftBaselineIsolation verifies #211:
// 1. Fresh DB bootstraps on sync_proposals and on recall (and RO recall errors cleanly).
// 2. Cross-machine sync_proposals refreshes changed, added, and reverted docs without drift.
// 3. Worker bare discover (and unprivileged MCP) refreshes recall WITHOUT accepting out-of-band drift.
func TestPhase2_211_CrossMachineRecallAndDriftBaselineIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	policyYAML := `max_diff_lines_default: 200
risk_classes:
  doc:
    max_diff_lines: 100
path_rules:
  - glob: "docs/**"
    risk_class: doc
`
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)
	orig := "# Quantum Guide\noriginal cobalt token\n"
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "guide.md"), []byte(orig), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	// Machine A, B, C: B starts fresh and ONLY calls sync_proposals; C starts fresh and ONLY calls recall!
	engA, err := Open(ctx, makeCfg("a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engB, err := Open(ctx, makeCfg("b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()
	engC, err := Open(ctx, makeCfg("c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engC.Close()

	// Point 1a: Fresh Machine B runs ONLY sync_proposals -> bootstraps index and recall finds guide.md!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-b"}); err != nil {
		t.Fatal(err)
	}
	recB, err := engB.Recall(ctx, memory.RecallRequest{Query: "cobalt", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil || len(recB.Targets) == 0 {
		t.Fatalf("#211 pt1: Machine B recall after sync_proposals should find cobalt, got %+v (err=%v)", recB.Targets, err)
	}

	// Point 1b: Fresh Machine C calls recall directly without discover -> auto-bootstraps and finds cobalt!
	recC, err := engC.Recall(ctx, memory.RecallRequest{Query: "cobalt", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil || len(recC.Targets) == 0 {
		t.Fatalf("#211 pt1: Machine C direct recall should auto-bootstrap and find cobalt, got %+v (err=%v)", recC.Targets, err)
	}

	// Point 1c: Strictly read-only fresh DB fails recall with a helpful command hint instead of silent 0 results!
	cfgD := makeCfg("d.db")
	engDInit, err := Open(ctx, cfgD)
	if err != nil {
		t.Fatal(err)
	}
	_ = engDInit.Close()
	engDRO, err := OpenReadOnly(ctx, cfgD)
	if err != nil {
		t.Fatal(err)
	}
	defer engDRO.Close()
	if _, err := engDRO.Recall(ctx, memory.RecallRequest{Query: "cobalt", Include: []string{"targets"}, SkipTelemetry: true}); err == nil {
		t.Fatalf("#211 pt1: read-only recall on unindexed root must fail with command hint, not return empty exit 0")
	}

	// Point 2: Machine A applies a modify + a brand-new add; B & C run ONLY sync_proposals!
	_, _ = engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	modPatch := "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,2 @@\n # Quantum Guide\n-original cobalt token\n+updated emerald token\n"
	pMod, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-a",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-211-MOD", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc",
			Scope: "docs", TargetRef: "ws:docs/guide.md", BaseSHA: testSHA256(orig),
			Summary: "switch to emerald", Patch: modPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-211-MOD", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pMod.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil {
		t.Fatal(err)
	}

	addPatch := "--- /dev/null\n+++ b/docs/new-note.md\n@@ -0,0 +1,2 @@\n+# New Note\n+sapphire knowledge\n"
	pAdd, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-a",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-211-ADD", Kind: "file_patch", ChangeKind: "add", RiskClass: "doc",
			Scope: "docs", TargetRef: "ws:docs/new-note.md", Summary: "add sapphire", Patch: addPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-211-ADD", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pAdd.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil {
		t.Fatal(err)
	}

	// B and C run ONLY sync_proposals -> recall finds BOTH emerald and sapphire, and drift stays 0!
	for name, eng := range map[string]*CoreEngine{"B": engB, "C": engC} {
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-" + name}); err != nil {
			t.Fatal(err)
		}
		if r1, err := eng.Recall(ctx, memory.RecallRequest{Query: "emerald", Include: []string{"targets"}, SkipTelemetry: true}); err != nil || len(r1.Targets) == 0 {
			t.Fatalf("#211 pt2: machine %s should find modified 'emerald', got %+v (err=%v)", name, r1.Targets, err)
		}
		if r2, err := eng.Recall(ctx, memory.RecallRequest{Query: "sapphire", Include: []string{"targets"}, SkipTelemetry: true}); err != nil || len(r2.Targets) == 0 {
			t.Fatalf("#211 pt2: machine %s should find added 'sapphire', got %+v (err=%v)", name, r2.Targets, err)
		}
		if dr, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true, Actor: "guardian-agent"}); err != nil || dr.DriftedCount != 0 {
			t.Fatalf("#211 pt2: machine %s drift should be 0 after sync, got %d: %+v", name, dr.DriftedCount, dr.Drift)
		}
	}

	// Machine A reverts the modify -> B & C run sync_proposals -> find 'cobalt' again and 0 drift!
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-211-MOD", Decision: "revert", Actor: "guardian-agent", Reason: "revert emerald",
	}); err != nil {
		t.Fatal(err)
	}
	for name, eng := range map[string]*CoreEngine{"B": engB, "C": engC} {
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "worker-" + name}); err != nil {
			t.Fatal(err)
		}
		if r1, err := eng.Recall(ctx, memory.RecallRequest{Query: "cobalt", Include: []string{"targets"}, SkipTelemetry: true}); err != nil || len(r1.Targets) == 0 {
			t.Fatalf("#211 pt2: machine %s should find reverted 'cobalt', got %+v (err=%v)", name, r1.Targets, err)
		}
		if dr, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true, Actor: "guardian-agent"}); err != nil || dr.DriftedCount != 0 {
			t.Fatalf("#211 pt2: machine %s drift should be 0 after revert sync, got %d: %+v", name, dr.DriftedCount, dr.Drift)
		}
	}

	// Point 4: Out-of-band edit + out-of-band new file on disk -> worker bare discover
	// refreshes recall WITHOUT hiding them from guardian's drift check!
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "guide.md"), []byte("# Quantum Guide\nout-of-band obsidian edit\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "untracked.md"), []byte("# Untracked\nsecret amber text\n"), 0o644)

	// Worker bare discover (both named worker and unprivileged MCP flag).
	wDisc, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "worker-b"})
	if err != nil {
		t.Fatal(err)
	}
	if unacc, _ := wDisc.Meta["unaccepted_edits"].(int); unacc < 2 {
		t.Fatalf("#211 pt4: expected unaccepted_edits >= 2 on worker discover, got meta=%+v", wDisc.Meta)
	}
	// Even with guardian actor, unprivileged MCP MUST NOT accept baseline!
	mcpDisc, err := engB.Discover(ctx, memory.DiscoverRequest{
		Mode: "presaturate", Actor: "guardian-agent", Options: map[string]any{"mcp_unprivileged": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if unacc, _ := mcpDisc.Meta["unaccepted_edits"].(int); unacc < 2 {
		t.Fatalf("#211 pt4: unprivileged MCP discover must never accept drift, got meta=%+v", mcpDisc.Meta)
	}

	// Recall on B DOES find the updated text and the new file!
	if rObs, err := engB.Recall(ctx, memory.RecallRequest{Query: "obsidian", Include: []string{"targets"}, SkipTelemetry: true}); err != nil || len(rObs.Targets) == 0 {
		t.Fatalf("#211 pt4: recall should find worker-refreshed 'obsidian', got %+v", rObs.Targets)
	}
	if rAmb, err := engB.Recall(ctx, memory.RecallRequest{Query: "amber", Include: []string{"targets"}, SkipTelemetry: true}); err != nil || len(rAmb.Targets) == 0 {
		t.Fatalf("#211 pt4: recall should find worker-refreshed 'amber', got %+v", rAmb.Targets)
	}

	// Drift check on B STILL reports BOTH modified guide.md and untracked.md!
	drB, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true, Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, d := range drB.Drift {
		kinds[d.RelPath] = d.Kind
	}
	if kinds["docs/guide.md"] != "modified" || kinds["docs/untracked.md"] != "untracked" {
		t.Fatalf("#211 pt4: worker discover hid out-of-band drift! got drift=%+v", drB.Drift)
	}

	// Privileged guardian bare discover accepts the baseline -> drift clears to 0!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	drAfter, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true, Actor: "guardian-agent"})
	if err != nil || drAfter.DriftedCount != 0 {
		t.Fatalf("#211 pt4: privileged guardian discover should accept baseline, got %d: %+v", drAfter.DriftedCount, drAfter.Drift)
	}
}
