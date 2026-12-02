package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func openSecondHostEngine(t *testing.T, rootDir, storeDir string) *engine.CoreEngine {
	t.Helper()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(t.TempDir(), "host_b.db")
	cfg.Lifecycle.QuorumLiveApply = true
	cfg.ProposalStore.Dir = storeDir
	cfg.ProposalStore.ManifestPath = filepath.Join(storeDir, "manifest.json")
	cfg.WriteRoots = []config.RootConfig{
		{
			ID:              "kb",
			Path:            rootDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "quorum",
			PolicyFile:      "policy.yaml",
			ExcludePaths:    []string{"policy.yaml"},
		},
	}
	eng, err := engine.Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open host B engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestIssue31And32_PatchSHASingleProposalPreReadAndCASWriteBack(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	engA, rootDir, storeDir, _ := setupRound2QuorumEnv(t, policy)
	engB := openSecondHostEngine(t, rootDir, storeDir)

	target := filepath.Join(rootDir, "shared.md")
	orig := []byte("alpha\nbeta\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	patch1 := "--- a/shared.md\n+++ b/shared.md\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+v1\n"
	patch2 := "--- a/shared.md\n+++ b/shared.md\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+v2\n"
	patch3 := "--- a/shared.md\n+++ b/shared.md\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+v3\n"

	// Host A creates P-shared at rev 1.
	addResp, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-shared",
			Decision:   "ADD",
			Kind:       "file_patch",
			RiskClass:  "fact",
			TargetRef:  "kb:shared.md",
			BaseSHA:    sha256Str(orig),
			Summary:    "rev 1",
			Patch:      patch1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if addResp.Proposal.PatchSHA == "" {
		t.Fatalf("expected PatchSHA to be populated on ADD")
	}

	// Host B syncs rev 1 into its local DB.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}

	// #31: Host B calling ADD with the same existing ProposalID MUST fail (file already exists on disk).
	if _, err := engB.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-shared",
			Decision:   "ADD",
			Kind:       "file_patch",
			RiskClass:  "fact",
			TargetRef:  "kb:shared.md",
			BaseSHA:    sha256Str(orig),
			Summary:    "duplicate id",
			Patch:      patch1,
		},
	}); err == nil {
		t.Fatalf("expected ADD with existing disk proposal file to fail")
	}

	// Host A supersedes P-shared to rev 2 while Host B's local DB is STILL at rev 1!
	supA, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-shared",
			Kind:             "file_patch",
			RiskClass:        "fact",
			TargetRef:        "kb:shared.md",
			BaseSHA:          sha256Str(orig),
			Summary:          "rev 2 from A",
			Patch:            patch2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if supA.Proposal.PatchRev != 2 {
		t.Fatalf("expected rev 2 from A, got %d", supA.Proposal.PatchRev)
	}

	// #31: Host B (stale DB at rev 1) records evidence WITHOUT PatchRev -> MUST sync disk first and file under rev 2 + rev 2's PatchSHA!
	evB, err := engB.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID: "P-shared",
			Kind:       "verified",
			RootConvID: "conv-b",
			TaskID:     "task-b",
		},
	})
	if err != nil {
		t.Fatalf("host B evidence: %v", err)
	}
	if evB.Evidence.PatchRev != 2 || evB.Evidence.PatchSHA != supA.Proposal.PatchSHA {
		t.Fatalf("expected evidence on rev 2 with patch_sha %q, got rev=%d sha=%q", supA.Proposal.PatchSHA, evB.Evidence.PatchRev, evB.Evidence.PatchSHA)
	}

	// #31: Host B (now at rev 2, let's have A supersede to rev 3? No, test B SUPERSEDE from stale rev 1 using a 3rd host C!).
	engC := openSecondHostEngine(t, rootDir, storeDir)
	// Sync C at rev 2, then A supersedes to rev 3? Even simpler: B calls SUPERSEDE now -> rev 3!
	supB, err := engC.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-shared",
			Kind:             "file_patch",
			RiskClass:        "fact",
			TargetRef:        "kb:shared.md",
			BaseSHA:          sha256Str(orig),
			Summary:          "rev 3 from C",
			Patch:            patch3,
		},
	})
	if err != nil {
		t.Fatalf("host C supersede without prior full sync: %v", err)
	}
	if supB.Proposal.PatchRev != 3 {
		t.Fatalf("expected host C supersede to advance to rev 3, got %d", supB.Proposal.PatchRev)
	}

	// #31: Verify mismatched patch_sha at same patch_rev is ignored by curator!
	// Write an evidence file claiming patch_rev=3 but with a DIFFERENT patch_sha.
	evDir := filepath.Join(storeDir, "evidence", "P-shared")
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mismatchEv := "---\nproposal_id: P-shared\nkind: hit\npatch_rev: 3\npatch_sha: 0000000000000000000000000000000000000000000000000000000000000000\nroot_conv_id: c-bad\ntask_id: t-bad\ncreated: 2026-12-01T00:00:00Z\n---\nmismatch\n"
	if err := os.WriteFile(filepath.Join(evDir, "c-bad--t-bad--rev3--hit.md"), []byte(mismatchEv), 0o644); err != nil {
		t.Fatal(err)
	}
	resCur, err := engA.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	// Note: rev 2's verified vote counts as a positive vote (hit) across revs, wait:
	// let's check specifically with require_verified: 1 or a fresh proposal with ONLY the mismatched patch_sha evidence!
	_ = resCur

	// Dedicated patch_sha mismatch check on a clean proposal:
	p2Resp, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-sha-only",
			Decision:   "ADD",
			Kind:       "file_patch",
			RiskClass:  "fact",
			TargetRef:  "kb:shared.md",
			BaseSHA:    sha256Str(orig),
			Summary:    "sha guard",
			Patch:      patch1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	evDir2 := filepath.Join(storeDir, "evidence", "P-sha-only")
	if err := os.MkdirAll(evDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	badEv2 := "---\nproposal_id: P-sha-only\nkind: verified\npatch_rev: 1\npatch_sha: deadbeef\nroot_conv_id: c1\ntask_id: t1\ncreated: 2026-12-01T00:00:00Z\n---\nwrong sha\n"
	if err := os.WriteFile(filepath.Join(evDir2, "c1--t1--rev1--verified.md"), []byte(badEv2), 0o644); err != nil {
		t.Fatal(err)
	}
	resSha, err := engA.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range resSha.Outcomes {
		if o.ProposalID == p2Resp.Proposal.ProposalID {
			if o.Status != "not_yet" || o.NetVotes != 0 {
				t.Fatalf("expected mismatched patch_sha evidence to be ignored (not_yet, 0 votes), got %+v", o)
			}
		}
	}

	// #32: CAS write-back prevents a stale DB (skip_sync) from overwriting higher rev on disk!
	// Advance P-sha-only on disk to rev 2 while engA DB still has rev 1, then try reject with SkipSync=true.
	pFile := filepath.Join(storeDir, "proposals", "P-sha-only.md")
	rawP, _ := os.ReadFile(pFile)
	higherRev := strings.Replace(string(rawP), "patch_rev: 1", "patch_rev: 2", 1)
	if err := os.WriteFile(pFile, []byte(higherRev), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-sha-only",
		Decision:   "reject",
		SkipSync:   true,
	}); err == nil || !strings.Contains(err.Error(), "disk patch_rev 2 > local patch_rev 1") {
		t.Fatalf("expected CAS write-back refusal when disk patch_rev > local patch_rev, got %v", err)
	}
	afterDisk, _ := os.ReadFile(pFile)
	if !strings.Contains(string(afterDisk), "patch_rev: 2") {
		t.Fatalf("disk file must remain at patch_rev 2 after CAS refusal")
	}
}

func TestIssue34_DriftDetectsAppliedElsewhereAndRefreshesHash(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	engA, rootDir, storeDir, _ := setupRound2QuorumEnv(t, policy)
	engB := openSecondHostEngine(t, rootDir, storeDir)

	target := filepath.Join(rootDir, "guide.md")
	orig := []byte("# Guide\nold\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	// Both hosts presaturate original state.
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootID: "kb"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootID: "kb"}); err != nil {
		t.Fatal(err)
	}

	// Host B proposes and applies a patch.
	patch := "--- a/guide.md\n+++ b/guide.md\n@@ -1,2 +1,2 @@\n # Guide\n-old\n+new\n"
	pB, err := engB.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:guide.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "update guide",
			Patch:     patch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pB.Proposal.ProposalID,
		Decision:   "approve",
		ApplyWrite: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Host A syncs proposal_store (getting applied proposal + snapshot mirror) and checks drift.
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	d1, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "kb"})
	if err != nil {
		t.Fatal(err)
	}
	if len(d1.Drift) != 1 || d1.Drift[0].Kind != "applied_elsewhere" || d1.Drift[0].ProposalID != pB.Proposal.ProposalID {
		t.Fatalf("expected applied_elsewhere drift referencing %s, got %+v", pB.Proposal.ProposalID, d1.Drift)
	}
	// Next check_drift on Host A should be completely clean because hash was refreshed!
	d2, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "kb"})
	if err != nil {
		t.Fatal(err)
	}
	if len(d2.Drift) != 0 {
		t.Fatalf("expected zero drift after applied_elsewhere hash refresh, got %+v", d2.Drift)
	}
}

func TestIssue35And36_MonotonicRevertStatusAndAppliedUnsyncedRetry(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, storeDir, _ := setupRound2QuorumEnv(t, policy)
	target := filepath.Join(rootDir, "m.md")
	orig := []byte("a\nb\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "--- a/m.md\n+++ b/m.md\n@@ -1,2 +1,2 @@\n a\n-b\n+B\n"

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:m.md",
			BaseSHA:   sha256Str(orig),
			Summary:   "upper B",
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
			Kind:       "hit",
			RootConvID: "c1",
			TaskID:     "t1",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// #36: Make proposals/ dir read-only so Markdown write-back fails AFTER live apply commits!
	propDir := filepath.Join(storeDir, "proposals")
	if err := os.Chmod(propDir, 0o555); err != nil {
		t.Skip("chmod unsupported")
	}
	defer func() { _ = os.Chmod(propDir, 0o755) }()

	res, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Status != "applied_unsynced" || len(res.AffectedIDs) != 1 || res.AffectedIDs[0] != pid {
		t.Fatalf("expected applied_unsynced with pid in AffectedIDs, got outcomes=%+v affected=%v", res.Outcomes, res.AffectedIDs)
	}
	// Restore writability and run curator again -> should retry writing status: applied to Markdown!
	if err := os.Chmod(propDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"}); err != nil {
		t.Fatal(err)
	}
	propFile := filepath.Join(propDir, pid+".md")
	mdAfterRetry, _ := os.ReadFile(propFile)
	if !strings.Contains(string(mdAfterRetry), "status: applied") {
		t.Fatalf("expected retried write-back to persist status: applied, got:\n%s", string(mdAfterRetry))
	}

	// #35: Revert the proposal, then simulate lagging Markdown that still says status: applied -> sync MUST keep status=reverted!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pid,
		Decision:   "revert",
		Actor:      "human",
	}); err != nil {
		t.Fatalf("revert: %v", err)
	}
	if err := os.WriteFile(propFile, mdAfterRetry, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if cat.Proposals[0].Status != "reverted" {
		t.Fatalf("sync MUST NOT downgrade reverted -> applied, got %q", cat.Proposals[0].Status)
	}
}

func TestIssue37And38_ClearContestedAndDryRunOverlay(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
objection_timeout_days: 7
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 2
    require_verified: 0
    cooldown_days: 14
  fast:
    quorum: 1
    require_verified: 0
`
	eng, rootDir, storeDir, _ := setupRound2QuorumEnv(t, policy)
	baseTime := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	eng.SetClock(func() time.Time { return baseTime })

	// #37: Contested clears to pending once objection ages past objection_timeout_days.
	f1 := filepath.Join(rootDir, "c.md")
	orig1 := []byte("one\ntwo\n")
	if err := os.WriteFile(f1, orig1, 0o644); err != nil {
		t.Fatal(err)
	}
	p1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:c.md",
			BaseSHA:   sha256Str(orig1),
			Summary:   "test contested clear",
			Patch:     "--- a/c.md\n+++ b/c.md\n@@ -1,2 +1,2 @@\n one\n-two\n+TWO\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID:    p1.Proposal.ProposalID,
			Kind:          "objection",
			ObjectionType: "wrong",
			RootConvID:    "c1",
			TaskID:        "t1",
		},
	}); err != nil {
		t.Fatal(err)
	}
	r1, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.Outcomes) != 1 || r1.Outcomes[0].Status != "contested" {
		t.Fatalf("expected contested, got %+v", r1.Outcomes)
	}
	// Advance clock 10 days (> 7d timeout).
	eng.SetClock(func() time.Time { return baseTime.AddDate(0, 0, 10) })
	r2, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.Outcomes) != 1 || r2.Outcomes[0].Status != "not_yet" {
		t.Fatalf("expected not_yet after objection timeout, got %+v", r2.Outcomes)
	}
	cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if cat.Proposals[0].Status != "pending" {
		t.Fatalf("expected contested status to be cleared to pending, got %q", cat.Proposals[0].Status)
	}
	mdRaw, _ := os.ReadFile(filepath.Join(storeDir, "proposals", p1.Proposal.ProposalID+".md"))
	if !strings.Contains(string(mdRaw), "status: pending") {
		t.Fatalf("expected Markdown status: pending after contested clear, got:\n%s", string(mdRaw))
	}

	// #38: Dry run with two proposals targeting the same file sees simulated conflict (needs_rebase + same_target_as).
	f2 := filepath.Join(rootDir, "same.md")
	orig2 := []byte("head\nline-x\ntail\n")
	if err := os.WriteFile(f2, orig2, 0o644); err != nil {
		t.Fatal(err)
	}
	pa, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fast",
			TargetRef: "kb:same.md",
			BaseSHA:   sha256Str(orig2),
			Summary:   "edit A",
			Patch:     "--- a/same.md\n+++ b/same.md\n@@ -1,3 +1,3 @@\n head\n-line-x\n+line-A\n tail\n",
			Evidence:  &memory.EvidenceInput{RootConvID: "ca", TaskID: "ta"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pb, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fast",
			TargetRef: "kb:same.md",
			BaseSHA:   sha256Str(orig2),
			Summary:   "edit B conflicting",
			Patch:     "--- a/same.md\n+++ b/same.md\n@@ -1,3 +1,3 @@\n head\n-line-x\n+line-B\n tail\n",
			Evidence:  &memory.EvidenceInput{RootConvID: "cb", TaskID: "tb"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dry, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.CuratorOutcome{}
	for _, o := range dry.Outcomes {
		byID[o.ProposalID] = o
	}
	if byID[pa.Proposal.ProposalID].Status != "would_apply" {
		t.Fatalf("expected first proposal would_apply, got %+v", byID[pa.Proposal.ProposalID])
	}
	if byID[pb.Proposal.ProposalID].Status != "contested" || !strings.Contains(strings.Join(byID[pb.Proposal.ProposalID].Hints, ","), "same_target_as:"+pa.Proposal.ProposalID) {
		t.Fatalf("expected second conflicting proposal to be contested with same_target_as hint in dry-run, got %+v", byID[pb.Proposal.ProposalID])
	}
}

func TestIssue40To46_PathCanonScopePrefixEvidenceValidationConfigRootAndDrift(t *testing.T) {
	ctx := context.Background()
	policy := `
rolling_window_days: 30
max_diff_lines_default: 200
risk_classes:
  fact:
    quorum: 1
    require_verified: 0
    cooldown_days: 30
`
	eng, rootDir, storeDir, dbPath := setupRound2QuorumEnv(t, policy)
	if err := os.MkdirAll(filepath.Join(rootDir, "roles", "eng"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "roles", "engineering"), 0o755); err != nil {
		t.Fatal(err)
	}
	engFile := filepath.Join(rootDir, "roles", "eng", "ROLE.md")
	enggFile := filepath.Join(rootDir, "roles", "engineering", "ROLE.md")
	if err := os.WriteFile(engFile, []byte("eng1\neng2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(enggFile, []byte("engg1\nengg2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// #40: Unclean target_ref ("kb:roles/./eng//ROLE.md") is canonicalized -> cooldown applies to clean path!
	p1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:roles/./eng//ROLE.md",
			BaseSHA:   sha256Str([]byte("eng1\neng2\n")),
			Summary:   "clean path test",
			Patch:     "--- a/roles/eng/ROLE.md\n+++ b/roles/eng/ROLE.md\n@@ -1,2 +1,2 @@\n eng1\n-eng2\n+eng2-v1\n",
			// #42: Omitted Kind defaults to "hit" on ADD too!
			Evidence: &memory.EvidenceInput{RootConvID: "c1", TaskID: "t1"},
		},
	})
	if err != nil {
		t.Fatalf("propose with unclean path & default ev kind: %v", err)
	}
	if p1.Proposal.TargetPath != "roles/eng/ROLE.md" || p1.Proposal.TargetRef != "kb:roles/eng/ROLE.md" {
		t.Fatalf("expected canonical target_path/target_ref, got %q / %q", p1.Proposal.TargetPath, p1.Proposal.TargetRef)
	}
	if p1.Evidence == nil || p1.Evidence.Kind != "hit" {
		t.Fatalf("expected nested ADD evidence to default kind=hit, got %+v", p1.Evidence)
	}

	// #42: Invalid nested evidence (missing task_id) MUST fail BEFORE creating proposal!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-must-not-exist",
			Decision:   "ADD",
			Kind:       "file_patch",
			RiskClass:  "fact",
			TargetRef:  "kb:roles/eng/ROLE.md",
			Summary:    "bad nested evidence",
			Evidence:   &memory.EvidenceInput{RootConvID: "c-only"},
		},
	}); err == nil {
		t.Fatalf("expected error on invalid nested evidence")
	}
	if _, err := os.Stat(filepath.Join(storeDir, "proposals", "P-must-not-exist.md")); !os.IsNotExist(err) {
		t.Fatalf("invalid nested evidence must not create proposal file on disk")
	}

	// Apply p1 live, then propose a second patch using unclean path -> MUST hit cooldown!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"}); err != nil {
		t.Fatal(err)
	}
	p2, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:roles//eng/./ROLE.md",
			BaseSHA:   sha256Str([]byte("eng1\neng2-v1\n")),
			Summary:   "second edit inside cooldown",
			Patch:     "--- a/roles/eng/ROLE.md\n+++ b/roles/eng/ROLE.md\n@@ -1,2 +1,2 @@\n eng1\n-eng2-v1\n+eng2-v2\n",
			Evidence:  &memory.EvidenceInput{RootConvID: "c2", TaskID: "t2"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// #41: Add a proposal in sibling scope path:roles/engineering -> curator --scope path:roles/eng MUST NOT settle it!
	pEngg, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "kb:roles/engineering/ROLE.md",
			BaseSHA:   sha256Str([]byte("engg1\nengg2\n")),
			Summary:   "sibling scope",
			Patch:     "--- a/roles/engineering/ROLE.md\n+++ b/roles/engineering/ROLE.md\n@@ -1,2 +1,2 @@\n engg1\n-engg2\n+engg2-v1\n",
			Evidence:  &memory.EvidenceInput{RootConvID: "c3", TaskID: "t3"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resScoped, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", Scope: "path:roles/eng"})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range resScoped.Outcomes {
		if o.ProposalID == pEngg.Proposal.ProposalID {
			t.Fatalf("#41: scope path:roles/eng MUST NOT match sibling path:roles/engineering!")
		}
		if o.ProposalID == p2.Proposal.ProposalID && o.Status != "cooldown" {
			t.Fatalf("#40: expected cooldown on canonicalized path, got %+v", o)
		}
	}

	// #43: Unknown root_id rejected at proposeAdd!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "file_patch",
			RiskClass: "fact",
			TargetRef: "nonexistent_root:foo.md",
			Summary:   "unknown root",
		},
	}); err == nil || !strings.Contains(err.Error(), "unknown root_id") {
		t.Fatalf("#43: expected unknown root_id error at proposeAdd, got %v", err)
	}

	// #43: SIDERA_REQUIRE_CONFIG=1 fails closed when no config found.
	emptyDir := t.TempDir()
	origWD, _ := os.Getwd()
	_ = os.Chdir(emptyDir)
	t.Setenv("SIDERA_CONFIG", "")
	t.Setenv("SIDERA_REQUIRE_CONFIG", "1")
	if _, err := config.Load(""); err == nil || !strings.Contains(err.Error(), "SIDERA_REQUIRE_CONFIG") {
		_ = os.Chdir(origWD)
		t.Fatalf("#43: expected SIDERA_REQUIRE_CONFIG error, got %v", err)
	}
	_ = os.Chdir(origWD)

	// #44: Renaming root_id for an existing path returns a conflict error on engine.Open!
	renameCfg := config.Default()
	renameCfg.Database.Path = dbPath
	renameCfg.WriteRoots = []config.RootConfig{{ID: "kb_renamed", Path: rootDir, AccessMode: "read_write"}}
	if engBad, err := engine.Open(ctx, renameCfg); err == nil {
		_ = engBad.Close()
		t.Fatalf("#44: expected conflict error when renaming root_id for same abs_path")
	}

	// #44: Proposal with unknown root_id synced from disk emits skipped outcome in curator!
	unknownProp := "---\nid: P-unknown-root\nkind: modify\nrisk_class: fact\ntarget_ref: ghost_root:x.md\nstatus: pending\n---\n\n## Problem\nghost\n\n## Patch (rev 1)\n\n```diff\n--- a/x.md\n+++ b/x.md\n@@ -1,1 +1,1 @@\n-a\n+b\n```\n"
	if err := os.WriteFile(filepath.Join(storeDir, "proposals", "P-unknown-root.md"), []byte(unknownProp), 0o644); err != nil {
		t.Fatal(err)
	}
	curUnk, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	foundSkipped := false
	for _, o := range curUnk.Outcomes {
		if o.ProposalID == "P-unknown-root" && o.Status == "skipped" && strings.Contains(o.Reason, "unknown root_id") {
			foundSkipped = true
		}
	}
	if !foundSkipped {
		t.Fatalf("#44: expected skipped outcome for unknown root_id, got %+v", curUnk.Outcomes)
	}

	// #45 & #46: Presaturate, write full manifest, then test filtered check_drift doesn't clobber manifest
	// and unreadable/escaped targets report unreadable/escapes_root!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootID: "kb"}); err != nil {
		t.Fatal(err)
	}
	fullDrift, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true})
	if err != nil {
		t.Fatal(err)
	}
	if fullDrift.ManifestPath == "" {
		t.Fatalf("expected full unfiltered check_drift to write configured manifest_path")
	}
	fullManifestBytes, err := os.ReadFile(fullDrift.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}

	// #46: Scoped check_drift MUST NOT overwrite configured manifest_path!
	scopedDrift, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", Scope: "path:roles/eng", IncludeUntracked: true})
	if err != nil {
		t.Fatal(err)
	}
	if scopedDrift.ManifestPath != "" {
		t.Fatalf("#46: scoped check_drift must not auto-write configured manifest_path, got %q", scopedDrift.ManifestPath)
	}
	afterScopedBytes, _ := os.ReadFile(fullDrift.ManifestPath)
	if string(afterScopedBytes) != string(fullManifestBytes) {
		t.Fatalf("#46: configured manifest_path was overwritten by scoped check_drift!")
	}
	// Explicit ManifestPath on scoped run records partial=true!
	partialPath := filepath.Join(t.TempDir(), "partial-manifest.json")
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", Scope: "path:roles/eng", ManifestPath: partialPath}); err != nil {
		t.Fatal(err)
	}
	rawPartial, _ := os.ReadFile(partialPath)
	var mDoc map[string]any
	if err := json.Unmarshal(rawPartial, &mDoc); err != nil || mDoc["partial"] != true {
		t.Fatalf("#46: expected partial=true in scoped explicit manifest, got %s", string(rawPartial))
	}

	// #45: Replace tracked file with a directory (EISDIR -> unreadable) and another with an escaping symlink (escapes_root).
	if err := os.Remove(engFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(engFile, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(enggFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, enggFile); err != nil {
		t.Fatal(err)
	}
	errDrift, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "kb"})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, item := range errDrift.Drift {
		kinds[item.RelPath] = item.Kind
	}
	if kinds["roles/eng/ROLE.md"] != "unreadable" {
		t.Fatalf("#45: expected unreadable for EISDIR target, got %+v", errDrift.Drift)
	}
	if kinds["roles/engineering/ROLE.md"] != "escapes_root" {
		t.Fatalf("#45: expected escapes_root for symlink escape, got %+v", errDrift.Drift)
	}
}

func TestIssue47To53_MemoryCoreAndNonPatchProposals(t *testing.T) {
	ctx := context.Background()
	eng, _, storeDir, _ := setupRound2QuorumEnv(t, "")
	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	eng.SetClock(func() time.Time { return baseTime })

	// #47 & #48: merge_memories & flag_suspect payloads survive Markdown sync AND approval writes Markdown back!
	m1, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "proj:a", Title: "Fact 1", Summary: "Keep me",
	}})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "proj:a", Title: "Fact 2", Summary: "Dup of fact 1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	mergeProp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "merge_memories",
			Scope:     "proj:a",
			TargetRef: m1.MemoryID,
			Summary:   "merge dup",
			Payload: map[string]any{
				"keep_id":        m1.MemoryID,
				"supersede_ids":  []any{m2.MemoryID},
				"merged_summary": "Combined canonical fact",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Run sync_proposals (simulating a curator run or fresh DB) -> payload MUST survive!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	mergeRes, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: mergeProp.Proposal.ProposalID,
		Decision:   "approve",
		Actor:      "human",
	})
	if err != nil {
		t.Fatalf("#47: approve merge_memories after sync failed: %v", err)
	}
	if mergeRes.Status != "applied" || len(mergeRes.AffectedIDs) != 1 || mergeRes.AffectedIDs[0] != m2.MemoryID {
		t.Fatalf("#47: unexpected merge result: %+v", mergeRes)
	}
	mdMerge, _ := os.ReadFile(filepath.Join(storeDir, "proposals", mergeProp.Proposal.ProposalID+".md"))
	if !strings.Contains(string(mdMerge), "status: applied") {
		t.Fatalf("#48: expected merge_memories approval to write status: applied to Markdown, got:\n%s", string(mdMerge))
	}

	// #49: 16 concurrent REINFORCE calls -> hit_count MUST be 17, and reinforcing archived/superseded fails!
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, rerr := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
				Decision: "REINFORCE",
				TargetID: m1.MemoryID,
			}})
			if rerr != nil {
				errs <- rerr
			}
		}()
	}
	wg.Wait()
	close(errs)
	for rerr := range errs {
		t.Fatalf("#49: concurrent reinforce failed: %v", rerr)
	}
	gotM1, err := eng.Recall(ctx, memory.RecallRequest{IDs: []string{m1.MemoryID}})
	if err != nil || len(gotM1.Memories) != 1 || gotM1.Memories[0].HitCount != 17 {
		t.Fatalf("#49: expected hit_count=17 after 16 concurrent reinforces, got %+v (err=%v)", gotM1.Memories, err)
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "REINFORCE",
		TargetID: m2.MemoryID, // superseded!
	}}); err == nil {
		t.Fatalf("#49: reinforcing superseded memory must fail")
	}

	// #50: Double SUPERSEDE and restore on superseded memory MUST fail!
	sup1, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "SUPERSEDE", TargetID: m1.MemoryID, Summary: "v2",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "SUPERSEDE", TargetID: m1.MemoryID, Summary: "duplicate v2",
	}}); err == nil {
		t.Fatalf("#50: second SUPERSEDE on already-superseded memory must fail")
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Op: "restore", TargetID: m1.MemoryID,
	}}); err == nil {
		t.Fatalf("#50: restoring a superseded memory must fail")
	}
	_ = sup1

	// #51: 120 archived memories matching "needle" must NOT crowd out 1 active in-scope memory in FTS!
	for i := 0; i < 120; i++ {
		r, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
			Decision: "ADD", Scope: "proj:noise", Title: fmt.Sprintf("needle noise %d", i), Summary: "needle keyword filler",
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
			Op: "archive", TargetID: r.MemoryID,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	activeNeedle, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "proj:target", Title: "needle signal", Summary: "the one active needle",
	}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := eng.Recall(ctx, memory.RecallRequest{Scope: "proj:target", Query: "needle", Include: []string{"memories"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Memories) != 1 || rec.Memories[0].ID != activeNeedle.MemoryID {
		t.Fatalf("#51: expected active in-scope memory %s despite 120 archived noise rows, got %+v", activeNeedle.MemoryID, rec.Memories)
	}

	// #52: Invalid expires_at rejected; expired memory filtered from Recall and Catalog counts!
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "proj:exp", Title: "bad exp", Summary: "s", ExpiresAt: "not-a-date",
	}}); err == nil {
		t.Fatalf("#52: expected invalid expires_at to be rejected")
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "proj:exp", Title: "expired item", Summary: "past ttl", ExpiresAt: "2026-11-01T00:00:00Z",
	}}); err != nil {
		t.Fatal(err)
	}
	recExp, err := eng.Recall(ctx, memory.RecallRequest{Scope: "proj:exp", Include: []string{"memories"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(recExp.Memories) != 0 {
		t.Fatalf("#52: expected expired memory to be filtered from Recall, got %+v", recExp.Memories)
	}
	catExp, err := eng.Catalog(ctx, memory.CatalogRequest{View: "l0", ScopePrefix: "proj:exp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(catExp.Scopes) != 0 {
		t.Fatalf("#52: expected expired memory to be excluded from Catalog scope counts, got %+v", catExp.Scopes)
	}

	// #53: Batch Record rolls back atomically if item 2 fails!
	if _, err := eng.Record(ctx, memory.RecordRequest{
		Batch: []memory.RecordItem{
			{Decision: "ADD", Scope: "proj:batch", Title: "batch item 1", Summary: "must roll back"},
			{Decision: "REINFORCE", TargetID: "mem_nonexistent"},
		},
	}); err == nil {
		t.Fatalf("#53: expected batch to fail on nonexistent target_id")
	}
	recBatch, err := eng.Recall(ctx, memory.RecallRequest{Scope: "proj:batch", Include: []string{"memories"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(recBatch.Memories) != 0 {
		t.Fatalf("#53: failed batch must roll back item 1 cleanly, got %+v", recBatch.Memories)
	}
}
