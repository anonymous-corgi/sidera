package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound4_84_FlagSuspectAndMergeMemoriesGuardStatusAndKeepID(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Create mem1, supersede it with mem2 -> mem1 is now "superseded".
	m1, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "ADD", Scope: "domain:x", MemoryType: "semantic", Title: "Old fact", Summary: "Old summary", Actor: "worker-1",
	}})
	m2, _ := eng.Record(ctx, memory.RecordRequest{RecordItem: memory.RecordItem{
		Decision: "SUPERSEDE", TargetID: m1.MemoryID, Title: "New fact", Summary: "New summary", Actor: "worker-1",
	}})

	// 1. flag_suspect targeting superseded mem1 MUST be refused with ErrConflict!
	pFlag, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "flag_suspect",
			Scope:     "domain:x",
			TargetRef: m1.MemoryID,
			Summary:   "Archive superseded memory",
			Rationale: "Should fail",
			Payload:   map[string]any{"archive": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.Resolve(ctx, memory.ResolveRequest{
		Mode:       "single",
		ProposalID: pFlag.Proposal.ProposalID,
		Decision:   "approve",
		Actor:      "guardian-agent",
	})
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#84: expected ErrConflict approving flag_suspect on superseded memory, got %v", err)
	}

	// 2. merge_memories with nonexistent keep_id MUST fail with ErrNotFound (never end applied!).
	pMissingKeep, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "merge_memories",
			Scope:     "domain:x",
			TargetRef: "mem_does_not_exist",
			Summary:   "Merge into missing keep_id",
			Rationale: "Should fail",
			Payload:   map[string]any{"keep_id": "mem_does_not_exist", "supersede_ids": []any{m2.MemoryID}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.Resolve(ctx, memory.ResolveRequest{
		Mode:       "single",
		ProposalID: pMissingKeep.Proposal.ProposalID,
		Decision:   "approve",
		Actor:      "guardian-agent",
	})
	if !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("#84: expected ErrNotFound for merge_memories with missing keep_id, got %v", err)
	}

	// 3. merge_memories attempting to re-point already-superseded m1 MUST fail with ErrConflict!
	pRepoint, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "propose",
		Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision:  "ADD",
			Kind:      "merge_memories",
			Scope:     "domain:x",
			TargetRef: m2.MemoryID,
			Summary:   "Re-point superseded memory",
			Rationale: "Should fail",
			Payload:   map[string]any{"keep_id": m2.MemoryID, "supersede_ids": []any{m1.MemoryID}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.Resolve(ctx, memory.ResolveRequest{
		Mode:       "single",
		ProposalID: pRepoint.Proposal.ProposalID,
		Decision:   "approve",
		Actor:      "guardian-agent",
	})
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#84: expected ErrConflict re-pointing already-superseded memory, got %v", err)
	}
}

func TestRound4_86_BatchAutoCheckDeduplicatesWithinSameTransaction(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	resp, err := eng.Record(ctx, memory.RecordRequest{
		Batch: []memory.RecordItem{
			{
				Mode:       "auto_check",
				Scope:      "domain:ops",
				MemoryType: "semantic",
				Title:      "Use WAL mode for local SQLite",
				Summary:    "Always enable WAL mode and busy_timeout for local SQLite databases.",
				Actor:      "worker-1",
			},
			{
				Mode:       "auto_check",
				Scope:      "domain:ops",
				MemoryType: "semantic",
				Title:      "Use WAL mode for local SQLite",
				Summary:    "Always enable WAL mode and busy_timeout for local SQLite databases.",
				Actor:      "worker-1",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(resp.Results))
	}
	if resp.Results[0].Status != "applied" {
		t.Fatalf("#86: expected first batch item applied, got %+v", resp.Results[0])
	}
	if resp.Results[1].Status != "needs_decision" || len(resp.Results[1].Candidates) == 0 {
		t.Fatalf("#86: expected second near-identical batch item to trigger needs_decision against item 0, got %+v", resp.Results[1])
	}
}

func TestRound4_90_CheckDriftWithExcludeSetsPartialAndProtectsManifest(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "keep.md"), []byte("# Keep\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "secret.md"), []byte("# Secret\n"), 0o644)

	manifestPath := filepath.Join(tmp, "manifest.json")
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.ManifestPath = manifestPath
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})

	// Unfiltered check writes full manifest with 2 entries and partial=false.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", IncludeUntracked: true}); err != nil {
		t.Fatal(err)
	}
	fullBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var fullDoc struct {
		Partial bool  `json:"partial"`
		Entries []any `json:"entries"`
	}
	_ = json.Unmarshal(fullBytes, &fullDoc)
	if fullDoc.Partial || len(fullDoc.Entries) != 2 {
		t.Fatalf("expected full manifest with 2 entries, got %+v", fullDoc)
	}

	// Filtered check with IgnoreGlobs MUST NOT overwrite configured full manifest!
	resExcl, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:             "check_drift",
		IncludeUntracked: true,
		IgnoreGlobs:      []string{"docs/secret.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resExcl.ManifestPath != "" {
		t.Fatalf("#90: expected excluded check_drift NOT to overwrite configured full manifest, got ManifestPath=%q", resExcl.ManifestPath)
	}
	// Explicit manifest path with IgnoreGlobs MUST set partial: true!
	explicitOut := filepath.Join(tmp, "partial.json")
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:             "check_drift",
		IncludeUntracked: true,
		IgnoreGlobs:      []string{"docs/secret.md"},
		ManifestPath:     explicitOut,
	}); err != nil {
		t.Fatal(err)
	}
	partBytes, _ := os.ReadFile(explicitOut)
	var partDoc struct {
		Partial bool `json:"partial"`
	}
	_ = json.Unmarshal(partBytes, &partDoc)
	if !partDoc.Partial {
		t.Fatalf("#90: expected explicit manifest with IgnoreGlobs to have partial=true, got %s", string(partBytes))
	}
}

func TestRound4_91_LifecycleTypoReportsOriginalLineAndTypeName(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "memory.yaml")
	// Line 1: version: 1
	// Line 2: # comment
	// Line 3: # comment
	// Line 4: lifecycle:
	// Line 5:   decay_lambda: 0
	// Line 6:   bogus_typo_key: true
	raw := "version: 1\n# pad1\n# pad2\nlifecycle:\n  decay_lambda: 0\n  bogus_typo_key: true\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(cfgPath)
	if err == nil {
		t.Fatalf("#91: expected typo under lifecycle to fail closed")
	}
	msg := err.Error()
	if !strings.Contains(msg, "line 6:") || !strings.Contains(msg, "config.LifecycleConfig") || strings.Contains(msg, "config.plain") {
		t.Fatalf("#91: expected exact line 6 and config.LifecycleConfig (no config.plain), got: %s", msg)
	}
}

func TestRound4_93_RejectCaseInsensitiveDuplicateChangeKindFloors(t *testing.T) {
	tmp := t.TempDir()
	polPath := filepath.Join(tmp, "dup-policy.yaml")
	pol := `risk_classes:
  doc_update:
    quorum: 1
  delete:
    quorum: 4
    human_only: true
change_kind_floors:
  Delete: delete
  delete: doc_update
`
	if err := os.WriteFile(polPath, []byte(pol), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := engine.LoadQuorumPolicy(tmp, polPath)
	if err == nil || !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("#93: expected ErrInvalidInput for case-variant duplicate change_kind_floors, got %v", err)
	}
	if !strings.Contains(err.Error(), "duplicate change_kind_floors") {
		t.Fatalf("#93: unexpected error message: %v", err)
	}
}

func TestRound4_94_MalformedPayloadJSONSurfacesWarningInsteadOfSilentDrop(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	propStore := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(propStore, "proposals"), 0o755)

	badMD := `---
id: P-BAD-JSON
kind: merge_memories
scope: global
target_ref: mem_1
patch_rev: 1
status: pending
created: 2026-12-01T00:00:00Z
---

## Problem
Merge two memories.

## Payload
` + "```json\n{invalid json here\n```\n"
	if err := os.WriteFile(filepath.Join(propStore, "proposals", "P-BAD-JSON.md"), []byte(badMD), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = propStore
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	syncResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatal(err)
	}
	if syncResp.SyncedProposals != 0 {
		t.Fatalf("#94: malformed ## Payload proposal should NOT sync silently, got SyncedProposals=%d", syncResp.SyncedProposals)
	}
	warns, _ := syncResp.Meta["warnings"].([]string)
	found := false
	for _, w := range warns {
		if strings.Contains(w, "invalid JSON in ## Payload") {
			found = true
		}
	}
	if !found {
		t.Fatalf("#94: expected warning mentioning invalid JSON in ## Payload, got Meta=%+v", syncResp.Meta)
	}
}
