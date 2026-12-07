package engine_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound4_148_MirrorReconcileRequiresMatchingPatchSHA(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	propStore := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(propStore, "snapshots"), 0o755)

	docPath := filepath.Join(rootDir, "docs", "note.md")
	orig := "# Note\n\nline 1\nline 2\n"
	_ = os.WriteFile(docPath, []byte(orig), 0o644)

	polPath := filepath.Join(tmp, "policy.yaml")
	_ = os.WriteFile(polPath, []byte("max_diff_lines_default: 100\nrisk_classes:\n  doc_update:\n    max_diff_lines: 100\npath_rules:\n  - glob: \"docs/**\"\n    risk_class: doc_update\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = propStore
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

	// Create proposal P-148 with body B1.
	patchB1 := "--- a/docs/note.md\n+++ b/docs/note.md\n@@ -1,4 +1,4 @@\n # Note\n \n line 1\n-line 2\n+line 2 from B1\n"
	p1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-148",
			Decision:   "ADD",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "doc_update",
			TargetRef:  "ws:docs/note.md",
			BaseSHA:    shaHex(orig),
			Summary:    "Edit note",
			Rationale:  "Test mirror patch_sha binding",
			Patch:      patchB1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	shaB1 := p1.Proposal.PatchSHA

	// Simulate crash AFTER disk write of B1 + mirror for B1, before DB commit.
	afterB1 := "# Note\n\nline 1\nline 2 from B1\n"
	_ = os.WriteFile(docPath, []byte(afterB1), 0o644)
	mirrorJSON, _ := json.Marshal(map[string]any{
		"snapshot_id":     "snap_b1",
		"proposal_id":     "P-148",
		"patch_rev":       1,
		"patch_sha":       shaB1,
		"root_id":         "ws",
		"rel_path":        "docs/note.md",
		"existed":         true,
		"pre_sha":         shaHex(orig),
		"post_sha":        shaHex(afterB1),
		"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(orig)),
		"created_at":      "2026-12-01T00:00:00Z",
	})
	_ = os.WriteFile(filepath.Join(propStore, "snapshots", "P-148--rev1.json"), mirrorJSON, 0o644)

	// Edit P-148.md in-place at the SAME rev=1 to body B2!
	mdPath := filepath.Join(propStore, "proposals", "P-148.md")
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatal(err)
	}
	editedMD := strings.Replace(string(mdBytes), "+line 2 from B1", "+line 2 from B2", 1)
	if err := os.WriteFile(mdPath, []byte(editedMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	shaB2 := cat.Proposals[0].PatchSHA
	if shaB2 == shaB1 {
		t.Fatalf("expected in-place edit to change patch_sha")
	}

	// Pinned apply of B2 MUST be refused with ErrConflict — must NEVER reconcile B1's mirror as B2 applied!
	_, err = eng.Resolve(ctx, memory.ResolveRequest{
		Mode:             "single",
		ProposalID:       "P-148",
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: 1,
		ExpectedPatchSHA: shaB2,
		Actor:            "guardian-agent",
	})
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#148: expected ErrConflict when mirror patch_sha mismatches edited B2 body, got %v", err)
	}
}

func TestRound4_149_StatefulDismissalsAutoResurfaceListAndUndo(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Create suspect memory with override_count=2.
	rec, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Decision:   "ADD",
			Scope:      "domain:ops",
			MemoryType: "semantic",
			Title:      "Retry budget",
			Summary:    "Default retry budget is 3 attempts",
			Actor:      "worker-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	memID := rec.MemoryID
	for i := 0; i < 2; i++ {
		if _, err := eng.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{Op: "override", TargetID: memID, Actor: "worker-1"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Dismiss at override_count=2.
	dis, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "dismiss",
		Actor: "guardian-agent",
		Dismiss: &memory.DismissInput{
			Kind:   "override_suspect",
			Key:    memID,
			Reason: "Reviewed at count 2",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dis.Meta["seen_value"] != "2" {
		t.Fatalf("#149: expected seen_value=\"2\", got %+v", dis.Meta)
	}

	// List dismissals -> shows entry with seen_value="2".
	listed, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:    "dismiss",
		Dismiss: &memory.DismissInput{List: true},
	})
	if err != nil || len(listed.Dismissals) != 1 || listed.Dismissals[0].SeenValue != "2" {
		t.Fatalf("#149: expected 1 listed dismissal with seen_value=2, got %+v err=%v", listed.Dismissals, err)
	}

	// Still hidden while override_count == 2.
	d1, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"suspects"}})
	if len(d1.OverrideSuspects) != 0 {
		t.Fatalf("#149: expected suspect suppressed at count 2, got %+v", d1.OverrideSuspects)
	}

	// Bump override_count to 3 -> MUST resurface automatically!
	_, _ = eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{Op: "override", TargetID: memID, Actor: "worker-1"},
	})
	d2, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"suspects"}})
	if len(d2.OverrideSuspects) != 1 || d2.OverrideSuspects[0].ID != memID {
		t.Fatalf("#149: expected suspect to resurface at count 3, got %+v", d2.OverrideSuspects)
	}

	// Re-dismiss at count 3, then Undo -> resurfaces immediately!
	_, _ = eng.Reflect(ctx, memory.ReflectRequest{
		Mode:    "dismiss",
		Actor:   "guardian-agent",
		Dismiss: &memory.DismissInput{Kind: "override_suspect", Key: memID},
	})
	undoResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:    "dismiss",
		Actor:   "guardian-agent",
		Dismiss: &memory.DismissInput{Kind: "override_suspect", Key: memID, Undo: true},
	})
	if err != nil || undoResp.Meta["removed"] != true {
		t.Fatalf("#149: undo failed: %+v err=%v", undoResp.Meta, err)
	}
	d3, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"suspects"}})
	if len(d3.OverrideSuspects) != 1 {
		t.Fatalf("#149: expected suspect visible after undo, got %+v", d3.OverrideSuspects)
	}
}

func TestRound4_150_ZeroHitQueryDismissAndResurface(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	eng.SetClock(func() time.Time { return now })

	// Worker recall produces 0 hits.
	_, _ = eng.Recall(ctx, memory.RecallRequest{Query: "obscure-missing-term", Actor: "worker-1"})
	d1, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
	if d1.SearchTelemetry == nil || len(d1.SearchTelemetry.ZeroHitQueries) != 1 {
		t.Fatalf("#150: expected 1 zero-hit query, got %+v", d1.SearchTelemetry)
	}

	// Guardian fixes doc, verifies with --skip-telemetry, and dismisses zero_hit_query.
	now = now.Add(time.Minute)
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "dismiss",
		Actor: "guardian-agent",
		Dismiss: &memory.DismissInput{
			Kind:   "zero_hit_query",
			Key:    "obscure-missing-term",
			Reason: "Added alias and verified via --skip-telemetry",
		},
	}); err != nil {
		t.Fatalf("#150 dismiss zero_hit_query failed: %v", err)
	}
	d2, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
	if len(d2.SearchTelemetry.ZeroHitQueries) != 0 {
		t.Fatalf("#150: expected dismissed zero-hit query cleared, got %+v", d2.SearchTelemetry.ZeroHitQueries)
	}

	// If a NEW zero-hit happens later (after dismissal), it MUST resurface!
	now = now.Add(time.Hour)
	_, _ = eng.Recall(ctx, memory.RecallRequest{Query: "obscure-missing-term", Actor: "worker-2"})
	d3, _ := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
	if len(d3.SearchTelemetry.ZeroHitQueries) != 1 {
		t.Fatalf("#150: expected new zero-hit after dismissal to resurface, got %+v", d3.SearchTelemetry.ZeroHitQueries)
	}
}

func TestRound4_151_FastDuplicatesPinPreservationFuzzyPreviewAndProposeAddOrder(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	docPath := filepath.Join(rootDir, "docs", "guide.md")
	orig := "# Guide\n\nline 1\nline 2\nline 3\nline 4\nline 5\n"
	_ = os.WriteFile(docPath, []byte(orig), 0o644)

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

	// 1. Fast duplicate_pairs + total/truncated metadata on 200 near-duplicates in one scope.
	batch := make([]memory.RecordItem, 0, 200)
	for i := 0; i < 200; i++ {
		batch = append(batch, memory.RecordItem{
			Decision:   "ADD",
			Scope:      "domain:perf",
			MemoryType: "semantic",
			Title:      fmt.Sprintf("SQLite WAL tuning rule %d", i),
			Summary:    "Always configure sqlite busy timeout and wal journal mode for reliable concurrent readers",
			Actor:      "worker-1",
		})
	}
	if _, err := eng.Record(ctx, memory.RecordRequest{Batch: batch}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"duplicates"}})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.DuplicatePairs) != 25 || diag.Meta["duplicate_pairs_truncated"] != true {
		t.Fatalf("#151: expected 25 truncated pairs + meta, got len=%d meta=%+v", len(diag.DuplicatePairs), diag.Meta)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("#151: duplicate_pairs took too long (%v) on 200 near-duplicates", elapsed)
	}

	// 2. record SUPERSEDE with extra --supersede-id preserves pin from merged memory!
	m1, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "domain:pin", MemoryType: "semantic", Title: "Unpinned A", Summary: "Unpinned item", Actor: "worker-1",
	}})
	pinTrue := true
	m2, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "domain:pin", MemoryType: "semantic", Title: "Pinned B", Summary: "Pinned item", Pinned: &pinTrue, Actor: "worker-1",
	}})
	merged, err := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision:     "SUPERSEDE",
		TargetID:     m1.MemoryID,
		SupersedeIDs: []string{m2.MemoryID},
		Title:        "Merged AB",
		Summary:      "Combined summary",
		Actor:        "guardian-agent",
	}})
	if err != nil {
		t.Fatal(err)
	}
	recM, _ := eng.Recall(ctx, memory.RecallRequest{IDs: []string{merged.MemoryID}, SkipTelemetry: true})
	if len(recM.Memories) != 1 || !recM.Memories[0].Pinned {
		t.Fatalf("#151: expected merged SUPERSEDE memory to preserve pin from supersede_ids, got %+v", recM.Memories)
	}

	// 3. --allow-fuzzy --dry-run returns preview_diff + preview_content + preview_post_sha!
	p, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision:   "ADD",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "doc_update",
			TargetRef:  "ws:docs/guide.md",
			BaseSHA:    shaHex(orig),
			Summary:    "Update line 4",
			Rationale:  "Test fuzzy preview",
			Patch:      "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -3,5 +3,5 @@\n line 1\n line 2\n line 3\n-line 4\n+line 4 updated\n line 5\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Diverge file at the top so diff shifts down and needs fuzzy context offset.
	diverged := "# Guide\n\nEXTRA HEADER LINE\nline 1\nline 2\nline 3\nline 4\nline 5\n"
	_ = os.WriteFile(docPath, []byte(diverged), 0o644)

	dry, err := eng.Resolve(ctx, memory.ResolveRequest{
		Mode:             "single",
		ProposalID:       p.Proposal.ProposalID,
		Decision:         "approve",
		ApplyWrite:       true,
		AllowFuzzy:       true,
		DryRun:           true,
		ExpectedPatchRev: p.Proposal.PatchRev,
		ExpectedPatchSHA: p.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#151 fuzzy dry-run failed: %v", err)
	}
	if dry.Meta["fuzzy_applied"] != true || dry.Meta["preview_diff"] == nil || dry.Meta["preview_content"] == nil || dry.Meta["preview_post_sha"] == nil {
		t.Fatalf("#151: expected preview_diff, preview_content, and preview_post_sha in fuzzy dry-run Meta, got %+v", dry.Meta)
	}
	if !strings.Contains(dry.Meta["preview_content"].(string), "EXTRA HEADER LINE") || !strings.Contains(dry.Meta["preview_content"].(string), "line 4 updated") {
		t.Fatalf("#151: unexpected preview_content: %q", dry.Meta["preview_content"])
	}

	// 4. proposeAdd writes Markdown BEFORE SQLite INSERT (failed write leaves ZERO orphan DB row!).
	// Point proposal_store.dir to a regular file so MkdirAll/writeProposalMarkdown fails deterministically!
	blockerFile := filepath.Join(tmp, "not-a-dir")
	_ = os.WriteFile(blockerFile, []byte("file"), 0o644)
	cfgBadStore := config.Default()
	cfgBadStore.Database.Path = filepath.Join(tmp, "badstore.db")
	cfgBadStore.ProposalStore.Dir = blockerFile
	engBad, err := engine.Open(ctx, cfgBadStore)
	if err != nil {
		t.Fatal(err)
	}
	defer engBad.Close()
	_, err = engBad.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-ORPHAN-TEST",
			Decision:   "ADD",
			Kind:       "custom",
			Scope:      "global",
			TargetRef:  "custom:x",
			Summary:    "Must not orphan DB row",
			Rationale:  "Test write order",
		},
	})
	if err == nil {
		t.Fatalf("#151: expected proposeAdd to fail when proposal_store.dir is not a directory")
	}
	catBad, _ := engBad.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if len(catBad.Proposals) != 0 {
		t.Fatalf("#151: failed Markdown write left orphan pending DB row: %+v", catBad.Proposals)
	}
}
