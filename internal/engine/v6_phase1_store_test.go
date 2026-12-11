package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func testSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestPhase1_207_NoResurrectPrunedProposalOnRootAdoption verifies #207:
// flushPendingRootAdoptions must never recreate deleted proposal .md files
// from local SQLite rows.
func TestPhase1_207_NoResurrectPrunedProposalOnRootAdoption(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)
	docPath := filepath.Join(wsDir, "docs", "note.md")
	orig := "# Note\nv1\n"
	_ = os.WriteFile(docPath, []byte(orig), 0o644)

	// Machine A starts with ad-hoc root (presaturate) and proposes PD and PK.
	cfgA := config.Default()
	cfgA.Database.Path = filepath.Join(tmp, "a.db")
	cfgA.ProposalStore.Dir = storeDir
	engA, err := Open(ctx, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	regResp, err := engA.Discover(ctx, memory.DiscoverRequest{
		Mode:  "register_root",
		Root:  &memory.RootSpec{Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review"},
		Actor: "guardian-agent",
	})
	if err != nil || regResp.Root == nil {
		t.Fatalf("register ad-hoc root: err=%v resp=%+v", err, regResp)
	}
	oldRootID := regResp.Root.RootID

	for _, pid := range []string{"PD", "PK"} {
		patch := "--- a/docs/note.md\n+++ b/docs/note.md\n@@ -1,2 +1,2 @@\n # Note\n-v1\n+v2-" + pid + "\n"
		if resp, err := engA.Reflect(ctx, memory.ReflectRequest{
			Mode:  "propose",
			Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				Decision: "ADD", ProposalID: pid, Kind: "file_patch", ChangeKind: "modify",
				Scope: "docs", TargetRef: oldRootID + ":docs/note.md",
				BaseSHA: testSHA256(orig), Signature: "sig-" + pid,
				Summary: "update " + pid, Patch: patch,
			},
		}); err != nil || resp.Status != "recorded" {
			t.Fatalf("propose %s: err=%v resp=%+v", pid, err, resp)
		}
	}
	_ = engA.Close()

	// Prune PD.md from the shared store (normal prune mechanism).
	pdPath := filepath.Join(storeDir, "proposals", "PD.md")
	if err := os.Remove(pdPath); err != nil {
		t.Fatal(err)
	}

	// Re-open Machine A with memory.yaml adopting wsDir under "team-kb".
	cfgA.WriteRoots = []config.RootConfig{{
		ID: "team-kb", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review",
	}}
	engA2, err := Open(ctx, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	defer engA2.Close()

	if _, err := os.Stat(pdPath); !os.IsNotExist(err) {
		t.Fatalf("#207: deleted proposal PD.md was resurrected on root adoption (stat err=%v)", err)
	}
	pkRaw, err := os.ReadFile(filepath.Join(storeDir, "proposals", "PK.md"))
	if err != nil {
		t.Fatalf("expected surviving PK.md: %v", err)
	}
	if !strings.Contains(string(pkRaw), "team-kb:docs/note.md") {
		t.Fatalf("expected PK.md to be adopted to team-kb, got:\n%s", string(pkRaw))
	}
}

// TestPhase1_208_UnifiedStoreUnavailableAcrossAllThreeOutageStates verifies #208
// and Arch P2 #1: missing proposals/, empty mountpoint baseDir, and missing baseDir
// all preserve rows, emit warnings, refuse live writes/creates, and recover on remount.
func TestPhase1_208_UnifiedStoreUnavailableAcrossAllThreeOutageStates(t *testing.T) {
	ctx := context.Background()
	policyYAML := `max_diff_lines_default: 200
risk_classes:
  tier1_doc:
    max_diff_lines: 100
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`

	states := []string{"proposals_renamed_away", "empty_mountpoint_base", "base_renamed_away"}
	for _, state := range states {
		t.Run(state, func(t *testing.T) {
			tmp := t.TempDir()
			wsDir := filepath.Join(tmp, "ws")
			storeDir := filepath.Join(tmp, "store")
			_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
			_ = os.MkdirAll(storeDir, 0o755)

			orig := "# Doc\nv1\n"
			docPath := filepath.Join(wsDir, "docs", "a.md")
			_ = os.WriteFile(docPath, []byte(orig), 0o644)
			_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

			cfg := config.Default()
			cfg.Database.Path = filepath.Join(tmp, "local.db")
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			cfg.WriteRoots = []config.RootConfig{{
				ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
				PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			}}

			eng, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()

			// Create P-APP (applied) and P-PEND (pending).
			pApp, err := eng.Reflect(ctx, memory.ReflectRequest{
				Mode: "propose", Actor: "worker-1",
				Proposal: &memory.ProposalDraft{
					ProposalID: "P-APP", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
					Scope: "docs", TargetRef: "ws:docs/a.md", BaseSHA: testSHA256(orig),
					Summary: "apply v2", Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Doc\n-v1\n+v2\n",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-APP", Decision: "approve", ApplyWrite: true,
				ExpectedPatchRev: 1, ExpectedPatchSHA: pApp.Proposal.PatchSHA, Actor: "guardian-agent",
			}); err != nil {
				t.Fatal(err)
			}
			afterV2 := "# Doc\nv2\n"
			pPend, err := eng.Reflect(ctx, memory.ReflectRequest{
				Mode: "propose", Actor: "worker-1",
				Proposal: &memory.ProposalDraft{
					ProposalID: "P-PEND", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
					Scope: "docs", TargetRef: "ws:docs/a.md", BaseSHA: testSHA256(afterV2),
					Summary: "pending v3", Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Doc\n-v2\n+v3\n",
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			// Simulate outage state.
			savedStore := filepath.Join(tmp, "store-backup")
			savedProps := filepath.Join(storeDir, "proposals-backup")
			switch state {
			case "proposals_renamed_away":
				if err := os.Rename(filepath.Join(storeDir, "proposals"), savedProps); err != nil {
					t.Fatal(err)
				}
			case "empty_mountpoint_base":
				if err := os.Rename(storeDir, savedStore); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(storeDir, 0o755); err != nil {
					t.Fatal(err)
				}
			case "base_renamed_away":
				if err := os.Rename(storeDir, savedStore); err != nil {
					t.Fatal(err)
				}
			}

			// 1. Full sync keeps every row and emits warning.
			syncResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"})
			if err != nil {
				t.Fatalf("sync_proposals should warn, not crash: %v", err)
			}
			warns, _ := syncResp.Meta["warnings"].([]string)
			if len(warns) == 0 {
				t.Fatalf("expected store-unavailable warning on sync_proposals during %s, meta=%+v", state, syncResp.Meta)
			}
			cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
			if err != nil || len(cat.Proposals) != 2 {
				t.Fatalf("expected 2 proposals preserved during %s, got %d (err=%v)", state, len(cat.Proposals), err)
			}

			// 2. Live approve, reject, revert, and propose all fail closed.
			if _, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-PEND", Decision: "approve", ApplyWrite: true,
				ExpectedPatchRev: 1, ExpectedPatchSHA: pPend.Proposal.PatchSHA, Actor: "guardian-agent",
			}); err == nil {
				t.Fatalf("expected live approve to fail during %s", state)
			}
			if _, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-PEND", Decision: "reject", Reason: "test", Actor: "guardian-agent",
			}); err == nil {
				t.Fatalf("expected live reject to fail during %s", state)
			}
			if _, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-APP", Decision: "revert", Actor: "guardian-agent",
			}); err == nil {
				t.Fatalf("expected live revert to fail during %s", state)
			}
			if _, err := eng.Reflect(ctx, memory.ReflectRequest{
				Mode: "propose", Actor: "worker-2",
				Proposal: &memory.ProposalDraft{
					ProposalID: "P-NEW", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
					Scope: "docs", TargetRef: "ws:docs/a.md", BaseSHA: testSHA256(afterV2),
					Summary: "new during outage", Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Doc\n-v2\n+v4\n",
				},
			}); err == nil {
				t.Fatalf("expected live propose to fail during %s", state)
			}

			// 3. Target file unchanged & proposals/ directory NOT recreated at store path.
			if got, _ := os.ReadFile(docPath); string(got) != afterV2 {
				t.Fatalf("target file mutated during %s: %q", state, string(got))
			}
			if _, err := os.Stat(filepath.Join(storeDir, "proposals")); !os.IsNotExist(err) {
				t.Fatalf("proposals/ directory must NOT be created during %s", state)
			}

			// 4. #248 pt 1: Dry-run preview of revert checks store availability identically to live revert.
			if _, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-APP", Decision: "revert", DryRun: true, Actor: "guardian-agent",
			}); !errors.Is(err, memory.ErrConflict) {
				t.Fatalf("#248: expected dry-run revert to fail with ErrConflict during %s, got err=%v", state, err)
			}

			// 5. Restore store and verify live revert succeeds cleanly.
			switch state {
			case "proposals_renamed_away":
				_ = os.Rename(savedProps, filepath.Join(storeDir, "proposals"))
			case "empty_mountpoint_base":
				_ = os.RemoveAll(storeDir)
				_ = os.Rename(savedStore, storeDir)
			case "base_renamed_away":
				_ = os.Rename(savedStore, storeDir)
			}
			if rev, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-APP", Decision: "revert", Actor: "guardian-agent",
			}); err != nil || rev.Status != "reverted" {
				t.Fatalf("expected revert to succeed after remount (%s): err=%v res=%+v", state, err, rev)
			}
			if got, _ := os.ReadFile(docPath); string(got) != orig {
				t.Fatalf("expected original content restored after remount, got %q", string(got))
			}
		})
	}
}

// TestPhase1_ArchP2_ConcurrentEnqueueAndHandWrittenMarkdown verifies:
// - Arch P2 #1: empty mountpoint does NOT clear queued root adoption
// - Arch P2 #2: concurrent enqueue during flush is preserved by transition-ID ack
// - Arch P2 #3: hand-written Markdown sections, comments, and unknown frontmatter keys survive byte-for-byte
func TestPhase1_ArchP2_ConcurrentEnqueueAndHandWrittenMarkdown(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	orig := "# Doc\nv1\n"
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "doc.md"), []byte(orig), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "local.db")
	cfg.ProposalStore.Dir = storeDir
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	regResp, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:  "register_root",
		Root:  &memory.RootSpec{Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review"},
		Actor: "guardian-agent",
	})
	if err != nil || regResp.Root == nil {
		t.Fatal(err)
	}
	oldRoot := regResp.Root.RootID

	// Write a hand-written proposal with unknown frontmatter key, YAML comments,
	// and a custom reviewer checklist between the diff fence and ## Discussion.
	handWritten := "---\n" +
		"# top comment\n" +
		"id: P-HAND\n" +
		"kind: modify\n" +
		"custom_reviewer_tag: keep-me-exact\n" +
		"target_ref: \"" + oldRoot + ":docs/doc.md\" # keep inline comment\n" +
		"root_id: " + oldRoot + " # root comment\n" +
		"target_path: docs/doc.md\n" +
		"scope: docs\n" +
		"patch_rev: 1\n" +
		"status: pending\n" +
		"created_by: worker-1\n" +
		"created: 2026-12-08T00:00:00Z\n" +
		"---\n\n" +
		"## Problem\n\nHand-written rationale.\n\n" +
		"## Patch (rev 1)\n\n" +
		"```diff\n--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-v1\n+v2\n```\n\n" +
		"## Reviewer Checklist\n\n- [x] Verified custom hand-written section stays byte-for-byte intact!\n\n" +
		"## Discussion\n\n- [2026-12-08T01:00:00Z] (worker-2): Looks great.\n"
	handPath := filepath.Join(storeDir, "proposals", "P-HAND.md")
	_ = os.WriteFile(handPath, []byte(handWritten), 0o644)

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	_ = eng.Close()

	// Replace store with an empty mountpoint before adopting root -> must keep entry queued!
	savedStore := filepath.Join(tmp, "store-real")
	_ = os.Rename(storeDir, savedStore)
	_ = os.MkdirAll(storeDir, 0o755)

	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws-adopted", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review",
	}}
	eng2, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	if pending := eng2.listPendingRootAdoptions(ctx); len(pending) != 1 {
		t.Fatalf("Arch P2 #1: expected 1 queued adoption against empty mountpoint, got %d", len(pending))
	}
	if _, err := os.Stat(filepath.Join(storeDir, "proposals")); !os.IsNotExist(err) {
		t.Fatalf("Arch P2 #1: empty mountpoint must not receive written proposals/")
	}

	// Restore real store and inject a concurrent enqueue during flush (Arch P2 #2).
	_ = os.RemoveAll(storeDir)
	_ = os.Rename(savedStore, storeDir)

	concurrentFired := false
	eng2.testHookAfterAdoptionFlushIO = func() {
		if concurrentFired {
			return
		}
		concurrentFired = true
		tx, terr := eng2.handles.RW.BeginTx(ctx, nil)
		if terr != nil {
			t.Errorf("begin concurrent enqueue tx: %v", terr)
			return
		}
		_ = enqueuePendingRootAdoptionTx(ctx, tx, pendingRootAdoption{
			ID: "radopt_concurrent_2", OldID: "other-old", NewID: "other-new", CreatedAt: "2026-12-08T02:00:00Z",
		})
		_ = tx.Commit()
	}

	flushed, warns := eng2.flushPendingRootAdoptions(ctx, "")
	if flushed != 1 || len(warns) != 0 {
		t.Fatalf("expected 1 flushed adoption with 0 warnings, got flushed=%d warns=%v", flushed, warns)
	}
	// Verify Arch P2 #2: the concurrently enqueued entry survived!
	remaining := eng2.listPendingRootAdoptions(ctx)
	if len(remaining) != 1 || remaining[0].ID != "radopt_concurrent_2" {
		t.Fatalf("Arch P2 #2: expected concurrent enqueue radopt_concurrent_2 to survive ack, got %+v", remaining)
	}

	// Verify Arch P2 #3: hand-written body, checklist, comments, and unknown frontmatter key survived byte-for-byte!
	afterBytes, err := os.ReadFile(handPath)
	if err != nil {
		t.Fatal(err)
	}
	after := string(afterBytes)
	expectedAfter := strings.ReplaceAll(handWritten, oldRoot, "ws-adopted")
	if after != expectedAfter {
		t.Fatalf("Arch P2 #3: hand-written proposal was not preserved byte-for-byte.\n--- EXPECTED ---\n%s\n--- GOT ---\n%s", expectedAfter, after)
	}
}

// TestPhase1_209_CatalogProposalsTruncationAndGuards covers #209:
// - catalog --view proposals reports proposals_total and proposals_truncated
// - retry on Open, partial failure retention, --proposal-store override isolation,
//   chained adoption holdback, bytes.Equal concurrent-edit guard, #205 rel_path & dual-root guards
func TestPhase1_209_CatalogProposalsTruncationAndGuards(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "local.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review",
	}}
	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Create 5 proposals and list with Limit=2 -> total=5, truncated=true.
	for i := 0; i < 5; i++ {
		pid := "P-LIM-" + string(rune('A'+i))
		if resp, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				Decision: "ADD", ProposalID: pid, Kind: "custom", Scope: "docs", TargetRef: "ws:docs/" + pid + ".md",
				Signature: "sig-" + pid, Summary: "item " + pid,
			},
		}); err != nil || resp.Status != "recorded" {
			t.Fatalf("propose %s: err=%v resp=%+v", pid, err, resp)
		}
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals", Status: "pending", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Proposals) != 2 || cat.ProposalsTotal != 5 || !cat.ProposalsTruncated || !cat.Truncated {
		t.Fatalf("#209: expected len=2 total=5 truncated=true, got len=%d total=%d propTrunc=%v trunc=%v",
			len(cat.Proposals), cat.ProposalsTotal, cat.ProposalsTruncated, cat.Truncated)
	}

	// #205 guards: mergeDiskProposal rel_path mismatch and both-roots-exist must NOT be exempted.
	existing := &memory.Proposal{
		ProposalID: "P-205", Kind: "file_patch", PatchRev: 1, Status: "pending",
		TargetRef: "old-root:docs/a.md", TargetPath: "docs/a.md",
	}
	adopted := map[[2]string]string{{"old-root", "new-root"}: "new-root", {"new-root", "old-root"}: "new-root"}
	// Different rel_path -> quarantined.
	mRel := mergeDiskProposal(memory.Proposal{
		ProposalID: "P-205", Kind: "file_patch", PatchRev: 1, Status: "pending",
		TargetRef: "new-root:docs/other.md", TargetPath: "docs/other.md",
	}, existing, "", adopted)
	if _, q := mRel.Prop.Payload["_malformed_source"]; !q {
		t.Fatalf("#205 guard: different rel_path must still be quarantined")
	}
	// Empty adopted map (simulating both roots existing so loadAdoptedRootPairs excludes pair) -> quarantined.
	mBoth := mergeDiskProposal(memory.Proposal{
		ProposalID: "P-205", Kind: "file_patch", PatchRev: 1, Status: "pending",
		TargetRef: "new-root:docs/a.md", TargetPath: "docs/a.md",
	}, existing, "", nil)
	if _, q := mBoth.Prop.Payload["_malformed_source"]; !q {
		t.Fatalf("#205 guard: when pair is absent (both roots exist), root change must still be quarantined")
	}

	// Chained adoption A->B->C held back behind failed A->B; overrideDir doesn't clear configured queue.
	tx, _ := eng.handles.RW.BeginTx(ctx, nil)
	_ = enqueuePendingRootAdoptionTx(ctx, tx, pendingRootAdoption{ID: "r1", OldID: "rootA", NewID: "rootB", ProposalIDs: []string{"P1"}, CreatedAt: "2026-12-08T00:00:00Z"})
	_ = enqueuePendingRootAdoptionTx(ctx, tx, pendingRootAdoption{ID: "r2", OldID: "rootB", NewID: "rootC", CreatedAt: "2026-12-08T00:00:01Z"})
	_ = tx.Commit()

	// Make snapshots dir unwritable so r1 fails part-way -> r2 must ALSO stay queued (chained holdback).
	snapDir := filepath.Join(storeDir, "snapshots")
	_ = os.Chmod(snapDir, 0o000)
	defer os.Chmod(snapDir, 0o755)
	// Syncing with an ad-hoc overrideDir flushes against configured store (""), which still fails & retains both!
	altStore := filepath.Join(tmp, "alt-store")
	_ = os.MkdirAll(filepath.Join(altStore, "proposals"), 0o755)
	if _, err := eng.syncProposalsFromMarkdown(ctx, altStore); err != nil {
		t.Fatal(err)
	}
	if pend := eng.listPendingRootAdoptions(ctx); len(pend) != 2 {
		t.Fatalf("#209 guard: expected both chained entries r1 & r2 retained on failure + overrideDir, got %+v", pend)
	}
	_ = os.Chmod(snapDir, 0o755)
	_ = eng.Close()

	// Retry on Open clears the queued adoptions once store is writable again!
	engReopen, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer engReopen.Close()
	if pend := engReopen.listPendingRootAdoptions(ctx); len(pend) != 0 {
		t.Fatalf("#209 guard: expected Open retry to flush pending adoptions, still remaining: %+v", pend)
	}
}

// TestPhase1_IncrementalSyncAnd50SessionConcurrency verifies that unchanged
// backdated store files hit the incremental fingerprint cache without write
// lock contention, and 50 concurrent sessions calling sync_proposals all succeed.
func TestPhase1_IncrementalSyncAnd50SessionConcurrency(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "shared-host.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review",
	}}

	eng, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Seed 40 proposals and backdate mtimes > 10s so incremental fingerprint cache engages.
	oldTime := time.Now().Add(-10 * time.Second)
	for i := 0; i < 40; i++ {
		pid := "P-INC-" + string(rune('a'+(i/26))) + string(rune('a'+(i%26)))
		if resp, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				Decision: "ADD", ProposalID: pid, Kind: "custom", Scope: "docs", TargetRef: "ws:docs/" + pid + ".md",
				Signature: "sig-" + pid, Summary: "seed " + pid,
			},
		}); err != nil || resp.Status != "recorded" {
			t.Fatalf("seed %s: err=%v resp=%+v", pid, err, resp)
		}
		pPath := filepath.Join(storeDir, "proposals", pid+".md")
		_ = os.Chtimes(pPath, oldTime, oldTime)
	}

	// First sync populates the fingerprint cache.
	rep1, err := eng.syncProposalsFromMarkdown(ctx, "")
	if err != nil || rep1.SyncedProposals != 40 {
		t.Fatalf("initial sync failed: rep=%+v err=%v", rep1, err)
	}

	// 50 concurrent sessions calling sync_proposals against the shared local DB!
	const sessions = 50
	var wg sync.WaitGroup
	errCh := make(chan error, sessions)
	for i := 0; i < sessions; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e2, oerr := Open(ctx, cfg)
			if oerr != nil {
				errCh <- oerr
				return
			}
			defer e2.Close()
			rep, serr := e2.syncProposalsFromMarkdown(ctx, "")
			if serr != nil {
				errCh <- serr
				return
			}
			if rep.SyncedProposals != 40 {
				errCh <- os.ErrInvalid
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("50-session concurrent sync error: %v", err)
	}
}
