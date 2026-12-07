package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestGroupADeleteSafety(t *testing.T) {
	orig := "line1\nline2\n"
	grown := "line1\nline2\nline3 added later\n"
	delPatch := "--- a/old.md\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-line1\n-line2\n"
	pd, err := engine.ParseUnifiedDiff(delPatch)
	if err != nil {
		t.Fatalf("parse delete diff: %v", err)
	}

	// 1. Delete without base_sha must fail (ErrNeedsRebase).
	if _, _, _, err := engine.ApplyUnifiedDiff([]byte(orig), true, pd, ""); !errors.Is(err, engine.ErrNeedsRebase) {
		t.Fatalf("expected ErrNeedsRebase for delete without base_sha, got: %v", err)
	}

	// 2. Delete on grown file (base_sha mismatch, hunks leave uncovered content) must fail!
	if _, _, _, err := engine.ApplyUnifiedDiff([]byte(grown), true, pd, shaHex(orig)); !errors.Is(err, engine.ErrNeedsRebase) {
		t.Fatalf("expected ErrNeedsRebase when delete leaves uncovered bytes, got: %v", err)
	}

	// 3. Delete covering the exact file with matching base_sha succeeds.
	if _, del, _, err := engine.ApplyUnifiedDiff([]byte(orig), true, pd, shaHex(orig)); err != nil || !del {
		t.Fatalf("expected full delete to succeed, got del=%v err=%v", del, err)
	}

	// 4. Delete with no patch and no base_sha fails lint on approve.
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  delete:\n    max_diff_lines: 50\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "old.md"), []byte(orig), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "human_review",
		PolicyFile:      "policy.md",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	_, err = eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-del-no-sha",
			ChangeKind: "delete",
			RiskClass:  "delete",
			Scope:      "docs",
			TargetRef:  "r1:old.md",
			Summary:    "delete without base_sha",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-del-no-sha",
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "missing_base_sha") {
		t.Fatalf("expected missing_base_sha refusal for patchless delete without base_sha, got: %v", err)
	}
}

func TestGroupAZeroContextInsertAndFuzzyGuard(t *testing.T) {
	orig := "a\nb\nc\nd\n"

	// 1. Single -U0 insertion: @@ -3,0 +4,1 @@ inserts AFTER line 3 ("c").
	u0 := "--- a/doc.md\n+++ b/doc.md\n@@ -3,0 +4,1 @@\n+NEW\n"
	pd, err := engine.ParseUnifiedDiff(u0)
	if err != nil {
		t.Fatal(err)
	}
	out, _, _, err := engine.ApplyUnifiedDiff([]byte(orig), true, pd, shaHex(orig))
	if err != nil {
		t.Fatalf("apply -U0: %v", err)
	}
	if string(out) != "a\nb\nc\nNEW\nd\n" {
		t.Fatalf("wrong -U0 insertion position: got %q, want %q", string(out), "a\nb\nc\nNEW\nd\n")
	}

	// 2. Multi-hunk -U0 insertions keep offset accurate across hunks.
	multiU0 := "--- a/doc.md\n+++ b/doc.md\n@@ -1,0 +2,1 @@\n+X\n@@ -3,0 +5,1 @@\n+Y\n"
	pdMulti, err := engine.ParseUnifiedDiff(multiU0)
	if err != nil {
		t.Fatal(err)
	}
	outMulti, _, _, err := engine.ApplyUnifiedDiff([]byte(orig), true, pdMulti, shaHex(orig))
	if err != nil {
		t.Fatalf("apply multi -U0: %v", err)
	}
	if string(outMulti) != "a\nX\nb\nc\nY\nd\n" {
		t.Fatalf("wrong multi -U0 output: got %q, want %q", string(outMulti), "a\nX\nb\nc\nY\nd\n")
	}

	// 3. -U0 insert when base_sha diverged must return ErrNeedsRebase (no context for fuzzy apply).
	if _, _, _, err := engine.ApplyUnifiedDiff([]byte("top\n"+orig), true, pd, shaHex(orig)); !errors.Is(err, engine.ErrNeedsRebase) {
		t.Fatalf("expected ErrNeedsRebase for fuzzy -U0 insert, got: %v", err)
	}

	// 4. Fuzzy search for hunk 2 cannot match lines newly inserted by hunk 1.
	doc := "h1\nbody\nfooter\n"
	patch := strings.Join([]string{
		"--- a/doc.md",
		"+++ b/doc.md",
		"@@ -1,1 +1,2 @@",
		" h1",
		"+target_marker",
		"@@ -3,1 +4,2 @@",
		" target_marker",
		"+after_marker",
		"",
	}, "\n")
	pdOverlap, err := engine.ParseUnifiedDiff(patch)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := engine.ApplyUnifiedDiff([]byte(doc), true, pdOverlap, "diverged-sha"); !errors.Is(err, engine.ErrNeedsRebase) {
		t.Fatalf("expected hunk 2 not to match hunk 1's inserted line, got err=%v", err)
	}
}

func TestGroupAEOLNewlineAndCanonicalTrailingBlank(t *testing.T) {
	// 1. CRLF preservation.
	crlfDoc := "line1\r\nline2\r\nline3\r\n"
	lfPatch := "--- a/win.md\n+++ b/win.md\n@@ -1,3 +1,4 @@\n line1\n line2\n+line2b\n line3\n"
	pd, err := engine.ParseUnifiedDiff(lfPatch)
	if err != nil {
		t.Fatal(err)
	}
	out, _, _, err := engine.ApplyUnifiedDiff([]byte(crlfDoc), true, pd, shaHex(crlfDoc))
	if err != nil {
		t.Fatal(err)
	}
	wantCRLF := "line1\r\nline2\r\nline2b\r\nline3\r\n"
	if string(out) != wantCRLF {
		t.Fatalf("CRLF not preserved: got %q, want %q", string(out), wantCRLF)
	}

	// 2. "\ No newline at end of file" cases.
	// 2a. Mid-file edit preserves missing trailing newline.
	noNL := "a\nb"
	pMid, err := engine.ParseUnifiedDiff("--- a/f.md\n+++ b/f.md\n@@ -1,1 +1,1 @@\n-a\n+A\n")
	if err != nil {
		t.Fatal(err)
	}
	outMid, _, _, err := engine.ApplyUnifiedDiff([]byte(noNL), true, pMid, shaHex(noNL))
	if err != nil || string(outMid) != "A\nb" {
		t.Fatalf("2a failed: err=%v got=%q", err, string(outMid))
	}

	// 2b. EOF edit adding trailing newline.
	pAddNL, err := engine.ParseUnifiedDiff("--- a/f.md\n+++ b/f.md\n@@ -1,2 +1,2 @@\n a\n-b\n\\ No newline at end of file\n+b\n")
	if err != nil {
		t.Fatal(err)
	}
	outAddNL, _, _, err := engine.ApplyUnifiedDiff([]byte(noNL), true, pAddNL, shaHex(noNL))
	if err != nil || string(outAddNL) != "a\nb\n" {
		t.Fatalf("2b failed: err=%v got=%q", err, string(outAddNL))
	}

	// 2c. EOF edit removing trailing newline.
	withNL := "a\nb\n"
	pDropNL, err := engine.ParseUnifiedDiff("--- a/f.md\n+++ b/f.md\n@@ -1,2 +1,2 @@\n a\n-b\n+b\n\\ No newline at end of file\n")
	if err != nil {
		t.Fatal(err)
	}
	outDropNL, _, _, err := engine.ApplyUnifiedDiff([]byte(withNL), true, pDropNL, shaHex(withNL))
	if err != nil || string(outDropNL) != "a\nb" {
		t.Fatalf("2c failed: err=%v got=%q", err, string(outDropNL))
	}

	// 2d. Unchanged context line at EOF lacking newline.
	pCtxNoNL, err := engine.ParseUnifiedDiff("--- a/f.md\n+++ b/f.md\n@@ -1,2 +1,2 @@\n-a\n+A\n b\n\\ No newline at end of file\n")
	if err != nil {
		t.Fatal(err)
	}
	outCtxNoNL, _, _, err := engine.ApplyUnifiedDiff([]byte(noNL), true, pCtxNoNL, shaHex(noNL))
	if err != nil || string(outCtxNoNL) != "A\nb" {
		t.Fatalf("2d failed: err=%v got=%q", err, string(outCtxNoNL))
	}

	// 3. Trailing empty context line survives propose -> Markdown -> fresh DB sync -> dry-run!
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    quorum: 1\n    require_verified: 0\n---\n"), 0o644)
	origDoc := "# Title\nbody\n\nnext\n"
	_ = os.WriteFile(filepath.Join(rootDir, "doc.md"), []byte(origDoc), 0o644)

	// LLM omitted leading space on trailing empty context line (ends in "\n\n").
	trailingBlankPatch := "--- a/doc.md\n+++ b/doc.md\n@@ -1,3 +1,4 @@\n # Title\n body\n+added\n\n"

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.ProposalStore.Dir = evoDir
		cfg.WriteRoots = []config.RootConfig{{
			ID:              "r1",
			Path:            rootDir,
			AccessMode:      "read_write",
			PromotionPolicy: "human_review",
			PolicyFile:      "policy.md",
		}}
		return cfg
	}

	eng1, err := engine.Open(ctx, makeCfg("db1.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-trailing-blank",
			ChangeKind: "modify",
			RiskClass:  "fact_fix",
			Scope:      "docs",
			TargetRef:  "r1:doc.md",
			BaseSHA:    shaHex(origDoc),
			Summary:    "trailing blank context line",
			Patch:      trailingBlankPatch,
		},
	}); err != nil {
		t.Fatalf("propose trailing blank patch: %v", err)
	}
	_ = eng1.Close()

	// Rebuild from Markdown into fresh DB and dry-run approve.
	eng2, err := engine.Open(ctx, makeCfg("db2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	res, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-trailing-blank",
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	})
	if err != nil || res.Status != "dry_run" || res.Meta["would_status"] != "applied" {
		t.Fatalf("expected dry_run would_status=applied after trailing blank round-trip, got err=%v res=%+v", err, res)
	}
}

func TestGroupADiffTargetPathMismatch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.MkdirAll(filepath.Join(evoDir, "proposals"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    max_diff_lines: 50\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "target.md"), []byte("# Doc\nline\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "human_review",
		PolicyFile:      "policy.md",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// 1. Propose rejects mismatched header path immediately.
	wrongPathPatch := "--- a/other.md\n+++ b/other.md\n@@ -1,2 +1,3 @@\n # Doc\n line\n+oops\n"
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-wrong-path",
			ChangeKind: "modify",
			RiskClass:  "fact_fix",
			Scope:      "docs",
			TargetRef:  "r1:target.md",
			Summary:    "wrong header path",
			Patch:      wrongPathPatch,
		},
	}); err == nil || !strings.Contains(err.Error(), "path_mismatch") {
		t.Fatalf("expected path_mismatch at propose, got: %v", err)
	}

	// 2. Hand-authored Markdown proposal with mismatched header is rejected on approve!
	badMD := "---\nid: P-hand-mismatch\nkind: modify\nrisk_class: fact_fix\ntarget_ref: r1:target.md\ntarget_path: target.md\npatch_rev: 1\nstatus: pending\ncreated: 2026-11-29T12:00:00Z\n---\n\n## Problem\n\nMismatch.\n\n## Patch (rev 1)\n\n```diff\n" + wrongPathPatch + "```\n\n## Discussion\n"
	if err := os.WriteFile(filepath.Join(evoDir, "proposals", "P-hand-mismatch.md"), []byte(badMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-hand-mismatch",
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "path_mismatch") {
		t.Fatalf("expected path_mismatch refusal on hand-authored proposal, got: %v", err)
	}
}

func TestGroupARevertSafetyAndRebuildMarkdownSync(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    max_diff_lines: 50\n---\n"), 0o644)
	orig := "# Doc\n- v1\n"
	targetPath := filepath.Join(rootDir, "doc.md")
	_ = os.WriteFile(targetPath, []byte(orig), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.ProposalStore.Dir = evoDir
		cfg.WriteRoots = []config.RootConfig{{
			ID:              "r1",
			Path:            rootDir,
			AccessMode:      "read_write",
			PromotionPolicy: "human_review",
			PolicyFile:      "policy.md",
		}}
		return cfg
	}

	eng, err := engine.Open(ctx, makeCfg("db1.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-rev-safe",
			ChangeKind: "modify",
			RiskClass:  "fact_fix",
			Scope:      "docs",
			TargetRef:  "r1:doc.md",
			BaseSHA:    shaHex(orig),
			Summary:    "update v1 to v2",
			Patch:      "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-- v1\n+- v2\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-rev-safe",
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate manual edit AFTER apply -> revert without Force MUST fail!
	laterEdit := "# Doc\n- v2\n- manual follow-up\n"
	_ = os.WriteFile(targetPath, []byte(laterEdit), 0o644)
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-rev-safe", Decision: "revert", Actor: "alice-op"}); err == nil {
		t.Fatalf("expected revert to refuse when file changed after apply")
	}
	// Verify file was NOT overwritten.
	if cur, _ := os.ReadFile(targetPath); string(cur) != laterEdit {
		t.Fatalf("refused revert modified file: %q", string(cur))
	}

	// Revert WITH Force succeeds and saves a pre-revert safety snapshot mirror.
	revResp, err := eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-rev-safe", Decision: "revert", Force: true, Reason: "force rollback", Actor: "alice-op"})
	if err != nil {
		t.Fatalf("force revert failed: %v", err)
	}
	if cur, _ := os.ReadFile(targetPath); string(cur) != orig {
		t.Fatalf("expected orig content restored, got %q", string(cur))
	}
	if revResp.Meta["pre_revert_snapshot_id"] == "" {
		t.Fatalf("expected pre_revert_snapshot_id in meta: %+v", revResp.Meta)
	}
	// Check pre-revert snapshot mirror exists alongside immutable pre-apply snapshot mirror.
	snaps, _ := os.ReadDir(filepath.Join(evoDir, "snapshots"))
	foundPreApply, foundPreRevert := false, false
	for _, s := range snaps {
		if s.Name() == "P-rev-safe--rev1.json" || s.Name() == "P-rev-safe.json" {
			foundPreApply = true
		}
		if strings.HasPrefix(s.Name(), "P-rev-safe--pre-revert-") {
			foundPreRevert = true
		}
	}
	if !foundPreApply || !foundPreRevert {
		t.Fatalf("expected both pre-apply and pre-revert snapshot mirrors, got %v", snaps)
	}

	// Second revert without Force must refuse because status is now 'reverted'.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-rev-safe", Decision: "revert", Actor: "alice-op"}); err == nil {
		t.Fatalf("expected revert to refuse when status is already reverted")
	}
	_ = eng.Close()

	// Now test A #6: apply a fresh proposal, DELETE the DB, open fresh DB, revert directly!
	_ = os.WriteFile(targetPath, []byte(orig), 0o644)
	engA, err := engine.Open(ctx, makeCfg("dbA.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-rebuild-rev",
			ChangeKind: "modify",
			RiskClass:  "fact_fix",
			Scope:      "docs",
			TargetRef:  "r1:doc.md",
			BaseSHA:    shaHex(orig),
			Summary:    "rebuild revert test",
			Patch:      "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-- v1\n+- v3\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-rebuild-rev",
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err != nil {
		t.Fatal(err)
	}
	_ = engA.Close()

	// Fresh DB (simulating DB drop) -> revert directly without manual sync_proposals!
	engB, err := engine.Open(ctx, makeCfg("dbB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()
	if _, err := engB.Resolve(ctx, memory.ResolveRequest{ProposalID: "P-rebuild-rev", Decision: "revert", Reason: "rollback after db drop", Actor: "alice-op"}); err != nil {
		t.Fatalf("revert after DB rebuild failed: %v", err)
	}
	mdBytes, _ := os.ReadFile(filepath.Join(evoDir, "proposals", "P-rebuild-rev.md"))
	if !strings.Contains(string(mdBytes), "status: reverted") {
		t.Fatalf("expected P-rebuild-rev.md updated to status: reverted, got:\n%s", string(mdBytes))
	}
	// Sync again and verify it stays reverted and cannot be re-applied!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-rebuild-rev",
		Decision:   "approve",
		ApplyWrite: true,
		Actor:      "alice-op",
	}); err == nil {
		t.Fatalf("reverted proposal unexpectedly re-applied after sync")
	}
}

func TestGroupAConcurrencyNonDowngradeAndTransientIO(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    max_diff_lines: 50\n---\n"), 0o644)
	orig := "# Doc\n- a\n"
	_ = os.WriteFile(filepath.Join(rootDir, "doc.md"), []byte(orig), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "human_review",
		PolicyFile:      "policy.md",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-conc",
			ChangeKind: "modify",
			RiskClass:  "fact_fix",
			Scope:      "docs",
			TargetRef:  "r1:doc.md",
			BaseSHA:    shaHex(orig),
			Summary:    "concurrent apply",
			Patch:      "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-- a\n+- b\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID: "P-conc",
			Kind:       "hit",
			PatchRev:   1,
			RootConvID: "c1",
			TaskID:     "t1",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Overlapping approve --apply-write calls serialize via flock and apply exactly once.
	var wg sync.WaitGroup
	var appliedCount int
	var mu sync.Mutex
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := eng.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-conc",
				Decision:   "approve",
				ApplyWrite: true,
				Actor:      "alice-op",
			})
			if err == nil && r.Status == "applied" {
				mu.Lock()
				appliedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if appliedCount != 1 {
		t.Fatalf("expected proposal applied exactly once across concurrent runs, got %d", appliedCount)
	}

	// 2. Non-downgrade: manually flip Markdown back to status: pending at same patch_rev -> sync keeps applied!
	propMDPath := filepath.Join(evoDir, "proposals", "P-conc.md")
	mdBytes, _ := os.ReadFile(propMDPath)
	lagged := strings.Replace(string(mdBytes), "status: applied", "status: pending", 1)
	_ = os.WriteFile(propMDPath, []byte(lagged), 0o644)

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cat.Proposals {
		if p.ProposalID == "P-conc" && p.Status != "applied" {
			t.Fatalf("sync downgraded applied proposal to %q", p.Status)
		}
	}

	// 3. Transient I/O error on evidence/<id> aborts sync and preserves existing evidence rows.
	if os.Geteuid() != 0 {
		evSub := filepath.Join(evoDir, "evidence", "P-conc")
		if err := os.Chmod(evSub, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(evSub, 0o755) }()

		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err == nil {
			t.Fatalf("expected sync_proposals to abort on unreadable evidence subdir")
		}
		evCat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "evidence", EntityID: "P-conc"})
		if err != nil || len(evCat.Evidence) != 1 {
			t.Fatalf("expected evidence preserved after transient I/O error, got err=%v count=%d", err, len(evCat.Evidence))
		}
		_ = os.Chmod(evSub, 0o755)
	}
}
