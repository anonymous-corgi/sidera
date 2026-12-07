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

func sha256Str(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// setupRound2PolicyEnv creates a temp workspace with a policy-backed human_review
// root, proposal_store, and customizable policy.yaml for round-2 regression tests.
func setupRound2PolicyEnv(t *testing.T, policyYAML string) (*engine.CoreEngine, string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "kb")
	storeDir := filepath.Join(tmp, "store")
	dbPath := filepath.Join(tmp, "memory.db")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	policyFile := ""
	if policyYAML != "" {
		if err := os.WriteFile(filepath.Join(rootDir, "policy.yaml"), []byte(policyYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		policyFile = "policy.yaml"
	}

	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.ProposalStore.Dir = storeDir
	cfg.ProposalStore.ManifestPath = filepath.Join(storeDir, "manifest.json")
	cfg.WriteRoots = []config.RootConfig{
		{
			ID:              "kb",
			Path:            rootDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "human_review",
			PolicyFile:      policyFile,
			ExcludePaths:    []string{"policy.yaml"},
		},
	}

	eng, err := engine.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, rootDir, storeDir, dbPath
}

func TestExcludePathsAndAutoSkipProposalStore(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "workspace")
	// Intentionally place proposal_store INSIDE the root to verify auto-exclusion.
	storeDir := filepath.Join(rootDir, ".sidera-store")
	if err := os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "private", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "vendor", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(rootDir, rel)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("docs/guide.md", "# Guide\nhello\n")
	mustWrite("private/secret.md", "# Secret\nignore me\n")
	mustWrite("private/nested/deep.md", "# Deep\nignore me too\n")
	mustWrite("vendor/pkg/readme.md", "# Vendor\n")
	mustWrite(".sidera-store/proposals/P1.md", "---\nid: P1\n---\n")
	mustWrite(".sidera-tmp-12345.md", "temp file\n")

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.ProposalStore.ManifestPath = filepath.Join(rootDir, "manifest.json")
	cfg.WriteRoots = []config.RootConfig{
		{
			ID:           "ws",
			Path:         rootDir,
			AccessMode:   "read_write",
			ExcludePaths: []string{"private"},
		},
	}

	eng, err := engine.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// Presaturate should index docs/guide.md and vendor/pkg/readme.md, but NEVER private/, .sidera-store/, or .sidera-tmp-*.
	pre, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootID: "ws"})
	if err != nil {
		t.Fatalf("presaturate: %v", err)
	}
	indexed := map[string]bool{}
	for _, tgt := range pre.Targets {
		indexed[tgt.RelPath] = true
	}
	if !indexed["docs/guide.md"] {
		t.Fatalf("expected docs/guide.md to be indexed, got %v", indexed)
	}
	for _, forbidden := range []string{"private/secret.md", "private/nested/deep.md", ".sidera-store/proposals/P1.md", ".sidera-tmp-12345.md"} {
		if indexed[forbidden] {
			t.Fatalf("expected %q to be excluded from presaturate", forbidden)
		}
	}

	// Add an untracked file under docs/ and another under vendor/ and check_drift with runtime IgnoreGlobs=["vendor/**"].
	mustWrite("docs/new.md", "# New\n")
	mustWrite("vendor/pkg/extra.md", "# Extra\n")
	mustWrite("manifest.json", "{}\n")

	drift, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:             "check_drift",
		RootID:           "ws",
		IncludeUntracked: true,
		IgnoreGlobs:      []string{"vendor/**"},
	})
	if err != nil {
		t.Fatalf("check_drift: %v", err)
	}
	var untracked []string
	for _, item := range drift.Drift {
		if item.Kind == "untracked" {
			untracked = append(untracked, item.RelPath)
		}
		if strings.HasPrefix(item.RelPath, "private/") || strings.HasPrefix(item.RelPath, ".sidera-store/") ||
			strings.HasPrefix(item.RelPath, "vendor/") || item.RelPath == "manifest.json" ||
			strings.HasPrefix(item.RelPath, ".sidera-tmp-") {
			t.Fatalf("excluded/internal path leaked into drift report: %+v", item)
		}
	}
	if len(untracked) != 1 || untracked[0] != "docs/new.md" {
		t.Fatalf("expected only docs/new.md untracked, got %v (full drift: %+v)", untracked, drift.Drift)
	}
}

func TestIssue20_DeleteFloorDerivesKindFromDiff(t *testing.T) {
	ctx := context.Background()
	policy := `
max_diff_lines_default: 200
risk_classes:
  fact:
    max_diff_lines: 100
  delete_floor:
    human_only: true
    max_removed_lines: 10
change_kind_floors:
  delete: delete_floor
`
	eng, rootDir, _, _ := setupRound2PolicyEnv(t, policy)
	target := filepath.Join(rootDir, "fact.md")
	orig := []byte("line 1\nline 2\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	delPatch := "--- a/fact.md\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-line 1\n-line 2\n"

	// 1. Mismatched explicit change_kind="modify" with +++ /dev/null MUST be rejected at propose.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "fact",
			TargetRef:  "kb:fact.md",
			BaseSHA:    sha256Str(orig),
			Summary:    "sneaky delete labelled modify",
			Patch:      delPatch,
		},
	}); err == nil || !strings.Contains(err.Error(), "change_kind_mismatch") {
		t.Fatalf("expected change_kind_mismatch error on mismatched delete, got %v", err)
	}

	// 2. Omitted change_kind with +++ /dev/null derives "delete" and inherits delete_floor (human_only).
	propResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:fact.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "delete with omitted change_kind",
			Patch:     delPatch,
		},
	})
	if err != nil {
		t.Fatalf("propose delete with omitted change_kind: %v", err)
	}
	if propResp.Proposal.ChangeKind != "delete" {
		t.Fatalf("expected derived change_kind=delete, got %q", propResp.Proposal.ChangeKind)
	}
	// Approving without AllowProtected MUST fail because delete_floor is human_only!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: propResp.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "allow-protected") {
		t.Fatalf("expected delete_floor human_only refusal without AllowProtected, got %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("target file should NOT have been deleted: %v", err)
	}
}

func TestIssue21And22_LockedCASForSupersedeRejectApprove(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, _, _ := setupRound2PolicyEnv(t, policy)
	target := filepath.Join(rootDir, "note.md")
	orig := []byte("alpha\nbeta\ngamma\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	patch1 := "--- a/note.md\n+++ b/note.md\n@@ -1,3 +1,3 @@\n alpha\n-beta\n+beta-v1\n gamma\n"
	patch2 := "--- a/note.md\n+++ b/note.md\n@@ -1,3 +1,3 @@\n alpha\n-beta\n+beta-v2\n gamma\n"

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:note.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "update beta",
			Patch:     patch1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pResp.Proposal.ProposalID

	// Apply live via approve --apply-write.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err != nil {
		t.Fatalf("approve --apply-write: %v", err)
	}

	// #22: Rejecting an already-applied proposal MUST fail and preserve status=applied.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "reject",
		Actor:      "alice-op",
	}); err == nil {
		t.Fatalf("expected reject on applied proposal to fail")
	}

	// #22: SUPERSEDE on an already-applied proposal MUST fail and preserve status=applied.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:           "SUPERSEDE",
			TargetProposalID:   pid,
			Kind:               "file_patch",
			RiskClass:          "fact",
			TargetRef:          "kb:note.md",
			BaseSHA:            sha256Str(orig),
			Summary:            "try reopen applied",
			Patch:              patch2,
		},
	}); err == nil {
		t.Fatalf("expected SUPERSEDE on applied proposal to fail")
	}

	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Proposals) != 1 || cat.Proposals[0].Status != "applied" || cat.Proposals[0].PatchRev != 1 {
		t.Fatalf("expected proposal to stay applied rev 1, got %+v", cat.Proposals)
	}
}

func TestIssue23_MalformedProposalQuarantinedAndOrphanedEvidenceWarned(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, storeDir, _ := setupRound2PolicyEnv(t, policy)
	target := filepath.Join(rootDir, "doc.md")
	orig := []byte("hello\nworld\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n hello\n-world\n+sidera\n"

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:doc.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "greet sidera",
			Patch:     patch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pResp.Proposal.ProposalID
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID: pid,
			Kind:       "verified",
			RootConvID: "c1",
			TaskID:     "t1",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupt the proposal Markdown file on disk (unquoted colon in signature + status: rejected).
	propFile := filepath.Join(storeDir, "proposals", pid+".md")
	corrupt := "---\nid: " + pid + "\nstatus: rejected\nsignature: bad: unquoted: colon\n---\n\n## Problem\ncorrupt\n"
	if err := os.WriteFile(propFile, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}

	// Also add an orphaned evidence file for a non-existent proposal.
	orphanDir := filepath.Join(storeDir, "evidence", "ghost-prop")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orphanEv := "---\nproposal_id: ghost-prop\nkind: hit\npatch_rev: 1\nroot_conv_id: c9\ntask_id: t9\n---\norphan\n"
	if err := os.WriteFile(filepath.Join(orphanDir, "c9--t9--rev1--hit.md"), []byte(orphanEv), 0o644); err != nil {
		t.Fatal(err)
	}

	// sync_proposals MUST quarantine pid as malformed_source and surface orphaned evidence warning!
	syncResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatal(err)
	}
	syncWarnings, _ := syncResp.Meta["warnings"].([]string)
	foundOrphanWarn := false
	for _, w := range syncWarnings {
		if strings.Contains(w, "ghost-prop") {
			foundOrphanWarn = true
		}
	}
	if !foundOrphanWarn {
		t.Fatalf("expected orphaned evidence warning for ghost-prop, got warnings: %v", syncWarnings)
	}

	// Single approve on quarantined proposal MUST be refused without mutating target file.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "malformed source") {
		t.Fatalf("expected approve on quarantined proposal to fail, got %v", err)
	}
	gotBytes, _ := os.ReadFile(target)
	if string(gotBytes) != string(orig) {
		t.Fatalf("corrupt proposal must not mutate target file, got %q", string(gotBytes))
	}
}

func TestIssue24_SyncNeverLowersPatchRevAndWarnsSameRevDivergence(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, storeDir, _ := setupRound2PolicyEnv(t, policy)
	target := filepath.Join(rootDir, "a.md")
	orig := []byte("one\ntwo\nthree\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	patch1 := "--- a/a.md\n+++ b/a.md\n@@ -1,3 +1,3 @@\n one\n-two\n+TWO-1\n three\n"
	patch2 := "--- a/a.md\n+++ b/a.md\n@@ -1,3 +1,3 @@\n one\n-two\n+TWO-2\n three\n"
	patch2Alt := "--- a/a.md\n+++ b/a.md\n@@ -1,3 +1,3 @@\n one\n-two\n+TWO-ALT\n three\n"

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:a.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "edit two",
			Patch:     patch1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pResp.Proposal.ProposalID
	propFile := filepath.Join(storeDir, "proposals", pid+".md")
	rev1Disk, err := os.ReadFile(propFile)
	if err != nil {
		t.Fatal(err)
	}

	// SUPERSEDE to rev 2.
	supResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: pid,
			Kind:             "file_patch",
			RiskClass:        "fact",
			TargetRef:        "kb:a.md",
			BaseSHA:          sha256Str(orig),
			Summary:          "edit two rev 2",
			Patch:            patch2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rev2SHA := supResp.Proposal.PatchSHA

	// Part A: Simulate stale rev-1 Markdown on disk -> sync MUST NOT lower DB patch_rev to 1 and MUST warn.
	rev2Disk, _ := os.ReadFile(propFile)
	if err := os.WriteFile(propFile, rev1Disk, 0o644); err != nil {
		t.Fatal(err)
	}
	syncA, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatal(err)
	}
	warnsA, _ := syncA.Meta["warnings"].([]string)
	if len(warnsA) == 0 {
		t.Fatalf("expected warning when disk patch_rev < DB patch_rev")
	}
	cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if cat.Proposals[0].PatchRev != 2 {
		t.Fatalf("DB patch_rev must remain 2, got %d", cat.Proposals[0].PatchRev)
	}

	// Part B: Same patch_rev=2 on disk with DIFFERENT patch text -> sync updates DB with warning,
	// and pinned ExpectedPatchSHA refuses applying the diverged patch!
	diverged := strings.Replace(string(rev2Disk), "+TWO-2", "+TWO-ALT", 1)
	if !strings.Contains(diverged, "+TWO-ALT") || !strings.Contains(patch2Alt, "+TWO-ALT") {
		t.Fatal("failed to construct diverged rev2 file")
	}
	if err := os.WriteFile(propFile, []byte(diverged), 0o644); err != nil {
		t.Fatal(err)
	}
	syncB, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatal(err)
	}
	warnsB, _ := syncB.Meta["warnings"].([]string)
	if len(warnsB) == 0 {
		t.Fatalf("expected warning on same-rev divergent patch")
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       pid,
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: 2,
		ExpectedPatchSHA: rev2SHA,
		Actor:            "alice-op",
	}); err == nil {
		t.Fatalf("expected pinned patch_sha to refuse applying diverged same-rev patch")
	}
	gotBytes, _ := os.ReadFile(target)
	if string(gotBytes) != string(orig) {
		t.Fatalf("target must remain untouched when same-rev patch diverged, got %q", string(gotBytes))
	}
}

func TestIssue25_RationaleCannotEraseOrHijackPatch(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, storeDir, _ := setupRound2PolicyEnv(t, policy)
	target := filepath.Join(rootDir, "r.md")
	orig := []byte("alpha\nbeta\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	realPatch := "--- a/r.md\n+++ b/r.md\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+REAL-PATCH\n"

	// Hostile rationale: contains an unclosed fence AND a fake "## Patch idea considered" with a quoted diff!
	hostileRationale := "Context:\n## Patch idea considered\n```diff\n--- a/r.md\n+++ b/r.md\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+HIJACKED\n```\nUnclosed fence below:\n```text\nnever closed"

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:r.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "test rationale sanitization",
			Rationale: hostileRationale,
			Patch:     realPatch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync into a fresh DB pointing at the same proposal_store to test full Markdown round-trip!
	cfg2 := config.Default()
	cfg2.Database.Path = filepath.Join(t.TempDir(), "fresh.db")
	cfg2.ProposalStore.Dir = storeDir
	cfg2.WriteRoots = []config.RootConfig{{ID: "kb", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "human_review", PolicyFile: "policy.yaml"}}
	eng2, err := engine.Open(context.Background(), cfg2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.Close() }()

	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Proposals) != 1 || cat.Proposals[0].ProposalID != pResp.Proposal.ProposalID {
		t.Fatalf("expected 1 synced proposal, got %+v", cat.Proposals)
	}
	gotPatch, _ := cat.Proposals[0].Payload["patch"].(string)
	if strings.TrimSpace(gotPatch) != strings.TrimSpace(realPatch) {
		t.Fatalf("patch was corrupted or hijacked after Markdown round-trip:\ngot:\n%s\nwant:\n%s", gotPatch, realPatch)
	}
}

func TestIssue26_DuplicateProposalIDHandledSafely(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, storeDir, _ := setupRound2PolicyEnv(t, policy)
	target := filepath.Join(rootDir, "dup.md")
	orig := []byte("one\ntwo\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	propDir := filepath.Join(storeDir, "proposals")
	if err := os.MkdirAll(propDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Case A: Canonical P1.md + copied z-copy.md with id: P1 -> canonical P1.md wins with warning!
	canonical := "---\nid: P1\nkind: modify\nrisk_class: fact\ntarget_ref: kb:dup.md\nbase_sha: " + sha256Str(orig) + "\npatch_rev: 1\nstatus: pending\n---\n\n## Problem\ncanonical\n\n## Patch (rev 1)\n\n```diff\n--- a/dup.md\n+++ b/dup.md\n@@ -1,2 +1,2 @@\n one\n-two\n+CANONICAL\n```\n"
	copyFile := strings.Replace(canonical, "+CANONICAL", "+HIJACKED", 1)
	if err := os.WriteFile(filepath.Join(propDir, "P1.md"), []byte(canonical), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "z-copy.md"), []byte(copyFile), 0o644); err != nil {
		t.Fatal(err)
	}

	// Case B: Two non-canonical files sharing id: P2 -> quarantined!
	nonCan1 := strings.ReplaceAll(canonical, "id: P1", "id: P2")
	nonCan2 := strings.Replace(nonCan1, "+CANONICAL", "+OTHER", 1)
	if err := os.WriteFile(filepath.Join(propDir, "copy-a.md"), []byte(nonCan1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "copy-b.md"), []byte(nonCan2), 0o644); err != nil {
		t.Fatal(err)
	}

	syncResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatal(err)
	}
	warnings, _ := syncResp.Meta["warnings"].([]string)
	if len(warnings) < 2 {
		t.Fatalf("expected duplicate-ID warnings, got %v", warnings)
	}

	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.Proposal{}
	for _, p := range cat.Proposals {
		byID[p.ProposalID] = p
	}
	p1Patch, _ := byID["P1"].Payload["patch"].(string)
	if !strings.Contains(p1Patch, "+CANONICAL") {
		t.Fatalf("expected canonical P1.md to win, got patch %q", p1Patch)
	}
	if _, ok := byID["P2"]; ok {
		// If present, must be quarantined.
		if _, mal := byID["P2"].Payload["_malformed_source"]; !mal {
			t.Fatalf("non-canonical duplicate P2 must not be synced cleanly")
		}
	}
}

func TestIssue27And28_MultiFileDiffRejectedAndEmptyBaseSHABlocksZeroContextInsert(t *testing.T) {
	// #27: Multi-file diff with second ---/+++ or diff --git must be rejected.
	multiDiff := `diff --git a/a.md b/a.md
--- a/a.md
+++ b/a.md
@@ -1,1 +1,1 @@
-oldA
+newA
diff --git a/b.md b/b.md
--- a/b.md
+++ b/b.md
@@ -1,1 +1,1 @@
-oldB
+newB
`
	if _, err := engine.ParseUnifiedDiff(multiDiff); err == nil {
		t.Fatalf("expected multi-file diff --git to be rejected")
	}

	dualHeader := `--- a/a.md
+++ b/a.md
@@ -1,1 +1,1 @@
-oldA
+newA
--- a/b.md
+++ b/b.md
@@ -1,1 +1,1 @@
-oldB
+newB
`
	if _, err := engine.ParseUnifiedDiff(dualHeader); err == nil {
		t.Fatalf("expected dual ---/+++ header diff to be rejected")
	}

	// #28: Empty base_sha blocks -U0 zero-context insert with ErrNeedsRebase,
	// while normal -U3 context diff still applies cleanly!
	zeroCtxDiff := "--- a/steps.md\n+++ b/steps.md\n@@ -2,0 +3,1 @@\n+caveat\n"
	pdZero, err := engine.ParseUnifiedDiff(zeroCtxDiff)
	if err != nil {
		t.Fatal(err)
	}
	cur := []byte("header\nstep one\nstep two\nstep three\n")
	if _, _, _, err := engine.ApplyUnifiedDiff(cur, true, pdZero, ""); err == nil {
		t.Fatalf("expected empty base_sha + -U0 zero-context insert to fail with ErrNeedsRebase")
	}

	ctxDiff := "--- a/steps.md\n+++ b/steps.md\n@@ -1,3 +1,4 @@\n step one\n step two\n+caveat\n step three\n"
	pdCtx, err := engine.ParseUnifiedDiff(ctxDiff)
	if err != nil {
		t.Fatal(err)
	}
	out, _, _, err := engine.ApplyUnifiedDiff(cur, true, pdCtx, "")
	if err != nil {
		t.Fatalf("expected normal context diff with empty base_sha to still work, got %v", err)
	}
	if !strings.Contains(string(out), "step two\ncaveat\nstep three") {
		t.Fatalf("unexpected context diff result: %q", string(out))
	}
}

func TestIssue29And39_HunklessDeleteLineCountAndMaxDiffLinesAboveDefault(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
  role_strict:
    quorum: 1
    require_verified: 0
    max_removed_lines: 1
  big_skill:
    quorum: 1
    require_verified: 0
    max_diff_lines: 400
path_rules:
  - glob: "ROLE.md"
    risk_class: role_strict
`
	eng, rootDir, _, _ := setupRound2PolicyEnv(t, policy)

	// #29: Hunkless delete on a 5-line ROLE.md MUST exceed max_removed_lines: 1.
	roleFile := filepath.Join(rootDir, "ROLE.md")
	roleBytes := []byte("l1\nl2\nl3\nl4\nl5\n")
	if err := os.WriteFile(roleFile, roleBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	hunklessDel := "--- a/ROLE.md\n+++ /dev/null\n"
	pDel, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			Kind:       "file_patch",
			ChangeKind: "delete",
			RiskClass:  "fact",
			TargetRef:  "kb:ROLE.md",
			BaseSHA:    sha256Str(roleBytes),
			Summary:    "delete role without hunks",
			Patch:      hunklessDel,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Single approve (both dry-run and live) MUST enforce hunkless delete lint_failed!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pDel.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "lint_failed") {
		t.Fatalf("expected dry-run approve to enforce hunkless delete lint_failed, got %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pDel.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "lint_failed") {
		t.Fatalf("expected approve to enforce hunkless delete lint_failed, got %v", err)
	}

	// #39: A 250-line add under risk_class big_skill (max_diff_lines: 400 > default 200) MUST pass lint!
	var addLines strings.Builder
	addLines.WriteString("--- /dev/null\n+++ b/big.md\n@@ -0,0 +1,250 @@\n")
	for i := 1; i <= 250; i++ {
		addLines.WriteString("+line content\n")
	}
	pBig, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			Kind:       "file_patch",
			ChangeKind: "add",
			RiskClass:  "big_skill",
			TargetRef:  "kb:big.md",
			Summary:    "add 250-line skill",
			Patch:      addLines.String(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resBig, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pBig.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	})
	if err != nil || resBig.Status != "dry_run" || resBig.Meta["would_status"] != "applied" {
		t.Fatalf("expected 250-line add under max_diff_lines=400 to pass dry-run (not clamped to 200), got err=%v res=%+v", err, resBig)
	}
}

func TestIssue30_ApproveProtectedGuardAndNonStrandedApproved(t *testing.T) {
	ctx := context.Background()
	policy := `
max_diff_lines_default: 200
risk_classes:
  fact:
    max_diff_lines: 100
path_rules:
  - glob: "CONSTITUTION.md"
    protected: true
`
	eng, rootDir, _, _ := setupRound2PolicyEnv(t, policy)
	constFile := filepath.Join(rootDir, "CONSTITUTION.md")
	orig := []byte("rule 1\nrule 2\n")
	if err := os.WriteFile(constFile, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "--- a/CONSTITUTION.md\n+++ b/CONSTITUTION.md\n@@ -1,2 +1,2 @@\n rule 1\n-rule 2\n+rule 2 revised\n"

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:CONSTITUTION.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "update constitution",
			Patch:     patch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := pResp.Proposal.ProposalID

	// 1. approve (with or without ApplyWrite) WITHOUT AllowProtected MUST be refused!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "allow-protected") {
		t.Fatalf("expected protected guard error on approve --apply-write without AllowProtected, got %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "approve",
		ApplyWrite: false,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "allow-protected") {
		t.Fatalf("expected protected guard error on non-writing approve without AllowProtected, got %v", err)
	}

	// 2. Human runs approve WITH AllowProtected (no ApplyWrite) -> status=approved (NOT stranded!).
	appResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:     pid,
		Decision:       "approve",
		ApplyWrite:     false,
		AllowProtected: true,
		Actor:          "alice-op",
	})
	if err != nil {
		t.Fatalf("human approve with AllowProtected: %v", err)
	}
	if appResp.Status != "approved" {
		t.Fatalf("expected approved status, got %q", appResp.Status)
	}

	// 3. Follow-up approve --apply-write on status=approved completes the apply cleanly!
	applyResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID:     pid,
		Decision:       "approve",
		ApplyWrite:     true,
		AllowProtected: true,
		Actor:          "alice-op",
	})
	if err != nil || applyResp.Status != "applied" {
		t.Fatalf("expected follow-up apply on approved proposal to succeed, got err=%v res=%+v", err, applyResp)
	}
	got, _ := os.ReadFile(constFile)
	if !strings.Contains(string(got), "rule 2 revised") {
		t.Fatalf("expected updated constitution content, got %q", string(got))
	}
}
