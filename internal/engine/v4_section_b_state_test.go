package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func setupSectionBGuardianEnv(t *testing.T, liveApply bool) (context.Context, *engine.CoreEngine, string, string, func()) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "docs-root")
	propDir := filepath.Join(tmp, "proposals")
	if err := os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "secret"), 0o755); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(tmp, "policy.yaml")
	policyYAML := `risk_classes:
  low:
    quorum: 1
    max_diff_lines: 100
path_rules:
  - glob: "docs/*.md"
    risk_class: low
`
	if err := os.WriteFile(policyPath, []byte(policyYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = liveApply
	cfg.Lifecycle.PromotionHitThreshold = 1
	cfg.ProposalStore.Dir = propDir
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "kb",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "guardian",
		PolicyFile:      policyPath,
		ExcludePaths:    []string{"secret/**"},
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("engine.Open: %v", err)
	}
	return ctx, eng, rootDir, propDir, func() { _ = eng.Close() }
}

func shaHexB(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestSectionB105_ApprovedProposalVisibilityAndNoPrematurePromote(t *testing.T) {
	ctx, eng, rootDir, _, cleanup := setupSectionBGuardianEnv(t, false) // guardian_live_apply=false
	defer cleanup()

	docPath := filepath.Join(rootDir, "docs", "runbook.md")
	orig := "# Runbook\n\nline one\n"
	if err := os.WriteFile(docPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// Record 3 L1 memories so they form a promotion cluster.
	conf := 0.9
	var memIDs []string
	for i := 0; i < 3; i++ {
		rec, err := eng.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{
				Actor:      "session-worker",
				Decision:   "ADD",
				Mode:       "force",
				Scope:      "docs/guide",
				MemoryType: "semantic",
				Title:      "Runbook tip " + string(rune('A'+i)),
				Summary:    "Always check metrics before restarting service " + string(rune('A'+i)),
				Confidence: &conf,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		memIDs = append(memIDs, rec.MemoryID)
	}

	// Diagnose should show the promotion cluster before any open proposal covers them.
	diag0, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag0.PromotionCandidates) == 0 {
		t.Fatalf("expected promotion cluster before proposal creation")
	}

	patch := "--- a/docs/runbook.md\n+++ b/docs/runbook.md\n@@ -1,3 +1,4 @@\n # Runbook\n \n line one\n+Always check metrics first.\n"
	propResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:    "ADD",
			ProposalID:  "P-B105",
			Kind:        "file_patch",
			ChangeKind:  "modify",
			RiskClass:   "low",
			TargetRef:   "kb:docs/runbook.md",
			Scope:       "docs/guide",
			Summary:     "Add metrics check to runbook",
			BaseSHA:     shaHexB([]byte(orig)),
			EvidenceIDs: memIDs,
			Payload:     map[string]any{"patch": patch},
		},
	})
	if err != nil {
		t.Fatalf("propose: %v", err)
	}

	// #98e: Promotion cluster must no longer repeat memories already covered by an open proposal.
	diag1, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag1.PromotionCandidates) != 0 {
		t.Fatalf("#98e: expected promotion clusters to exclude memories covered by open proposal, got %+v", diag1.PromotionCandidates)
	}

	// Guardian trying live apply with guardian_live_apply=false gets actionable hint (#105).
	_, err = eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B105",
		Decision:         "approve",
		ApplyWrite:       true,
		Actor:            "guardian-agent",
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: propResp.Proposal.PatchSHA,
	})
	if err == nil || !strings.Contains(err.Error(), "guardian_live_apply: true") {
		t.Fatalf("#105: expected actionable guardian_live_apply hint, got err=%v", err)
	}

	// Non-writing approve succeeds, marks status=approved, does NOT promote memories (#105).
	appResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B105",
		Decision:         "approve",
		ApplyWrite:       false,
		Actor:            "guardian-agent",
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: propResp.Proposal.PatchSHA,
	})
	if err != nil || appResp.Status != "approved" {
		t.Fatalf("non-writing approve failed: status=%q err=%v", appResp.Status, err)
	}

	// Verify memories are still active (NOT promoted yet).
	recBefore, err := eng.Recall(ctx, memory.RecallRequest{IDs: memIDs, Include: []string{"memories"}, IncludeArchived: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(recBefore.Memories) != len(memIDs) {
		t.Fatalf("expected %d memories, got %d", len(memIDs), len(recBefore.Memories))
	}
	for _, m := range recBefore.Memories {
		if m.Status != "active" {
			t.Fatalf("#105: memory %s prematurely transitioned to %q before file apply", m.ID, m.Status)
		}
	}

	// #105: Approved-but-unapplied file proposal MUST stay visible in diagnose pending_proposals
	// and be flagged awaiting_human when guardian_live_apply=false!
	diag2, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag2.PendingProposals) != 1 || diag2.PendingProposals[0].ProposalID != "P-B105" {
		t.Fatalf("#105: expected approved file proposal P-B105 in diagnose pending_proposals, got %+v", diag2.PendingProposals)
	}
	if !diag2.PendingProposals[0].AwaitingHuman {
		t.Fatalf("#105: expected approved proposal under guardian_live_apply=false to have AwaitingHuman=true")
	}

	// Human applies the approved proposal -> NOW memories become promoted!
	applyResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B105",
		Decision:         "approve",
		ApplyWrite:       true,
		Actor:            "alice-op",
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: propResp.Proposal.PatchSHA,
	})
	if err != nil || applyResp.Status != "applied" {
		t.Fatalf("human apply failed: status=%q err=%v", applyResp.Status, err)
	}
	recAfter, err := eng.Recall(ctx, memory.RecallRequest{IDs: memIDs, Include: []string{"memories"}, IncludeArchived: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range recAfter.Memories {
		if m.Status != "promoted" {
			t.Fatalf("#105: expected memory %s to be promoted after file apply, got %q", m.ID, m.Status)
		}
	}
}

func TestSectionB106_UnsyncedWriteBackSurfacedAndRepairedBySync(t *testing.T) {
	ctx, eng, rootDir, propDir, cleanup := setupSectionBGuardianEnv(t, true)
	defer cleanup()

	docPath := filepath.Join(rootDir, "docs", "ops.md")
	orig := "# Ops\n\nhello\n"
	if err := os.WriteFile(docPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	patch := "--- a/docs/ops.md\n+++ b/docs/ops.md\n@@ -1,3 +1,4 @@\n # Ops\n \n hello\n+world\n"
	propResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			ProposalID: "P-B106",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "low",
			TargetRef:  "kb:docs/ops.md",
			Scope:      "docs/guide",
			Summary:    "Update ops doc",
			BaseSHA:    shaHexB([]byte(orig)),
			Payload:    map[string]any{"patch": patch},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate write-back failure on apply by making proposals dir read-only.
	mdDir := filepath.Join(propDir, "proposals")
	if err := os.Chmod(mdDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(mdDir, 0o755) }()

	appResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B106",
		Decision:         "approve",
		ApplyWrite:       true,
		Actor:            "guardian-agent",
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: propResp.Proposal.PatchSHA,
	})
	if err != nil {
		t.Fatalf("expected applied_unsynced without error, got err=%v", err)
	}
	if appResp.Status != "applied_unsynced" {
		t.Fatalf("#106: expected applied_unsynced, got %q", appResp.Status)
	}

	// Diagnose surfaces unsynced_writebacks read-only without mutating disk.
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	unsynced, _ := diag.Meta["unsynced_writebacks"].([]string)
	if len(unsynced) != 1 || unsynced[0] != "P-B106" {
		t.Fatalf("#106: expected unsynced_writebacks=[P-B106], got %+v", diag.Meta["unsynced_writebacks"])
	}

	// Restore write permission and run Discover(sync_proposals) — must repair write-back
	// cleanly WITHOUT needing curator run / quorum_live_apply!
	if err := os.Chmod(mdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	syncResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatalf("sync_proposals: %v", err)
	}
	if syncResp.Meta["writebacks_repaired"] != 1 {
		t.Fatalf("#106: expected writebacks_repaired=1, got %+v", syncResp.Meta)
	}
	mdBytes, err := os.ReadFile(filepath.Join(mdDir, "P-B106.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mdBytes), "status: applied") {
		t.Fatalf("#106: expected repaired markdown status: applied, got:\n%s", string(mdBytes))
	}

	// Also verify reverted_unsynced when revert markdown write-back fails (#106).
	if err := os.Chmod(mdDir, 0o555); err != nil {
		t.Fatal(err)
	}
	revResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-B106",
		Decision:   "revert",
		Actor:      "guardian-agent",
	})
	if err != nil {
		t.Fatalf("revert should return reverted_unsynced, got err=%v", err)
	}
	if revResp.Status != "reverted_unsynced" {
		t.Fatalf("#106: expected reverted_unsynced, got %q", revResp.Status)
	}
	if err := os.Chmod(mdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	syncResp2, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatal(err)
	}
	if syncResp2.Meta["writebacks_repaired"] != 1 {
		t.Fatalf("#106: expected revert writeback repair=1, got %+v", syncResp2.Meta)
	}
	mdBytes2, _ := os.ReadFile(filepath.Join(mdDir, "P-B106.md"))
	if !strings.Contains(string(mdBytes2), "status: reverted") {
		t.Fatalf("#106: expected repaired markdown status: reverted, got:\n%s", string(mdBytes2))
	}
}

func TestSectionB107_SnapshotMirrorCrashRecoveryAndRevKeying(t *testing.T) {
	ctx, eng, rootDir, propDir, cleanup := setupSectionBGuardianEnv(t, true)
	defer cleanup()

	docPath := filepath.Join(rootDir, "docs", "crash.md")
	orig := "# Crash Test\n\nline 1\n"
	if err := os.WriteFile(docPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	patch1 := "--- a/docs/crash.md\n+++ b/docs/crash.md\n@@ -1,3 +1,4 @@\n # Crash Test\n \n line 1\n+line 2\n"
	prop1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			ProposalID: "P-B107-PRE",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "low",
			TargetRef:  "kb:docs/crash.md",
			Scope:      "docs/guide",
			Summary:    "Crash recovery test patch",
			BaseSHA:    shaHexB([]byte(orig)),
			Payload:    map[string]any{"patch": patch1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Case 1 (#107): Leftover mirror from crash BEFORE target write (target still at PreSHA).
	snapDir := filepath.Join(propDir, "snapshots")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleMirror := map[string]any{
		"snapshot_id":     "snap_stale_pre",
		"proposal_id":     "P-B107-PRE",
		"patch_rev":       1,
		"root_id":         "kb",
		"rel_path":        "docs/crash.md",
		"existed":         true,
		"pre_sha":         shaHexB([]byte(orig)),
		"post_sha":        shaHexB([]byte("# Crash Test\n\nline 1\nline 2\n")),
		"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(orig)),
		"created_at":      "2026-01-01T00:00:00Z",
	}
	rawStale, _ := json.Marshal(staleMirror)
	if err := os.WriteFile(filepath.Join(snapDir, "P-B107-PRE--rev1.json"), rawStale, 0o644); err != nil {
		t.Fatal(err)
	}

	app1, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B107-PRE",
		Decision:         "approve",
		ApplyWrite:       true,
		Actor:            "guardian-agent",
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: prop1.Proposal.PatchSHA,
	})
	if err != nil || app1.Status != "applied" {
		t.Fatalf("#107: expected pre-write stale mirror recovery to apply cleanly, got status=%q err=%v", app1.Status, err)
	}

	// Case 2 (#107): Leftover mirror from crash AFTER target write (target already equals PostSHA)
	// AND SUPERSEDE rev 2 does not collide with an older rev 1 mirror!
	after1 := "# Crash Test\n\nline 1\nline 2\n"
	patch2a := "--- a/docs/crash.md\n+++ b/docs/crash.md\n@@ -2,3 +2,4 @@\n \n line 1\n line 2\n+line 3a\n"
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			ProposalID: "P-B107-POST",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "low",
			TargetRef:  "kb:docs/crash.md",
			Scope:      "docs/guide",
			Summary:    "Crash recovery post-write test",
			BaseSHA:    shaHexB([]byte(after1)),
			Payload:    map[string]any{"patch": patch2a},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Plant an orphan rev1 mirror and SUPERSEDE to rev2.
	_ = os.WriteFile(filepath.Join(snapDir, "P-B107-POST--rev1.json"), rawStale, 0o644)

	patch2b := "--- a/docs/crash.md\n+++ b/docs/crash.md\n@@ -2,3 +2,4 @@\n \n line 1\n line 2\n+line 3b\n"
	prop2b, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-B107-POST",
			Kind:             "file_patch",
			ChangeKind: "modify",
			RiskClass:  "low",
			TargetRef:  "kb:docs/crash.md",
			Scope:      "docs/guide",
			Summary:    "Crash recovery post-write test",
			BaseSHA:    shaHexB([]byte(after1)),
			Payload:    map[string]any{"patch": patch2b},
		},
	})
	if err != nil {
		t.Fatalf("supersede rev2: %v", err)
	}

	// Simulate crash AFTER disk write of rev2 before DB commit: write target to PostSHA + plant rev2 mirror.
	after2b := "# Crash Test\n\nline 1\nline 2\nline 3b\n"
	if err := os.WriteFile(docPath, []byte(after2b), 0o644); err != nil {
		t.Fatal(err)
	}
	postMirror := map[string]any{
		"snapshot_id":     "snap_post_rev2",
		"proposal_id":     "P-B107-POST",
		"patch_rev":       2,
		"patch_sha":       prop2b.Proposal.PatchSHA,
		"root_id":         "kb",
		"rel_path":        "docs/crash.md",
		"existed":         true,
		"pre_sha":         shaHexB([]byte(after1)),
		"post_sha":        shaHexB([]byte(after2b)),
		"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(after1)),
		"created_at":      "2026-01-01T00:01:00Z",
	}
	rawPost, _ := json.Marshal(postMirror)
	if err := os.WriteFile(filepath.Join(snapDir, "P-B107-POST--rev2.json"), rawPost, 0o644); err != nil {
		t.Fatal(err)
	}

	app2, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B107-POST",
		Decision:         "approve",
		ApplyWrite:       true,
		Actor:            "guardian-agent",
		ExpectedPatchRev: 2,
		ExpectedPatchSHA: prop2b.Proposal.PatchSHA,
	})
	if err != nil || app2.Status != "applied" || app2.SnapshotID != "snap_post_rev2" {
		t.Fatalf("#107: expected post-write mirror reconciliation to succeed, got status=%q snap=%q err=%v", app2.Status, app2.SnapshotID, err)
	}
	if app2.Meta["reconciled_from_mirror"] != true {
		t.Fatalf("#107: expected reconciled_from_mirror=true in meta, got %+v", app2.Meta)
	}
}

func TestSectionB108_SupersedeGuardianValidationAndScopePreservation(t *testing.T) {
	ctx, eng, rootDir, _, cleanup := setupSectionBGuardianEnv(t, true)
	defer cleanup()

	docPath := filepath.Join(rootDir, "docs", "scoped.md")
	orig := "---\nscope: custom/deep-scope\n---\n# Scoped Doc\n\nline 1\n"
	if err := os.WriteFile(docPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(rootDir, "secret", "keys.md")
	if err := os.WriteFile(secretPath, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// Create valid proposal with a DIFFERENT scope ("proposal/wrong-scope") than the target's real scope.
	patch := "--- a/docs/scoped.md\n+++ b/docs/scoped.md\n@@ -3,4 +3,5 @@\n ---\n # Scoped Doc\n \n line 1\n+line 2\n"
	propResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			ProposalID: "P-B108",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "low",
			TargetRef:  "kb:docs/scoped.md",
			Scope:      "proposal/wrong-scope",
			Summary:    "Update scoped doc",
			BaseSHA:    shaHexB([]byte(orig)),
			Payload:    map[string]any{"patch": patch},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// #108: SUPERSEDE cannot pivot target to excluded/unlisted path on guardian root!
	badPatch := "--- a/secret/keys.md\n+++ b/secret/keys.md\n@@ -1 +1,2 @@\n secret\n+leaked\n"
	_, err = eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "session-worker",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-B108",
			Kind:             "file_patch",
			ChangeKind: "modify",
			RiskClass:  "low",
			TargetRef:  "kb:secret/keys.md",
			Scope:      "docs/guide",
			Summary:    "Try pivoting to excluded path",
			BaseSHA:    shaHexB([]byte("secret\n")),
			Payload:    map[string]any{"patch": badPatch},
		},
	})
	if err == nil {
		t.Fatalf("#108: expected SUPERSEDE targeting excluded path on guardian root to be rejected")
	}

	// Apply P-B108 and verify target keeps its real frontmatter scope ("custom/deep-scope"), NOT "proposal/wrong-scope"!
	app, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-B108",
		Decision:         "approve",
		ApplyWrite:       true,
		Actor:            "guardian-agent",
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: propResp.Proposal.PatchSHA,
	})
	if err != nil || app.Status != "applied" {
		t.Fatalf("apply P-B108 failed: status=%q err=%v", app.Status, err)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range cat.Targets {
		if tgt.TargetKey == "kb:docs/scoped.md" {
			if tgt.Scope != "custom/deep-scope" {
				t.Fatalf("#108: target scope clobbered to %q (expected custom/deep-scope)", tgt.Scope)
			}
			return
		}
	}
	t.Fatalf("target kb:docs/scoped.md not found in catalog")
}
