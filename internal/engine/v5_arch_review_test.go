package engine_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestArchReview_P1_PromotionPolicyMatrixEnforcedOnWritableRoots(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	roDir := filepath.Join(tmp, "ro")
	prDir := filepath.Join(tmp, "pr")
	hrDir := filepath.Join(tmp, "hr")
	autoDir := filepath.Join(tmp, "auto")
	gDir := filepath.Join(tmp, "guard")
	for _, d := range []string{roDir, prDir, hrDir, autoDir, filepath.Join(gDir, "docs")} {
		_ = os.MkdirAll(d, 0o755)
	}

	orig := "# Doc\nline1\n"
	for _, p := range []string{
		filepath.Join(roDir, "doc.md"),
		filepath.Join(prDir, "doc.md"),
		filepath.Join(hrDir, "doc.md"),
		filepath.Join(autoDir, "doc.md"),
		filepath.Join(gDir, "docs", "doc.md"),
	} {
		_ = os.WriteFile(p, []byte(orig), 0o644)
	}
	polPath := filepath.Join(gDir, ".sidera-policy.yaml")
	_ = os.WriteFile(polPath, []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{
		{ID: "ro", Path: roDir, AccessMode: "read_write", PromotionPolicy: "read_only"},
		{ID: "pr", Path: prDir, AccessMode: "read_write", PromotionPolicy: "pr_only"},
		{ID: "hr", Path: hrDir, AccessMode: "read_write", PromotionPolicy: "human_review"},
		{ID: "auto", Path: autoDir, AccessMode: "read_write", PromotionPolicy: "auto"},
		{ID: "guard", Path: gDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml"},
	}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	makeProp := func(id, targetRef, rel string) memory.Proposal {
		t.Helper()
		resp, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: id,
				Kind:       "file_patch",
				ChangeKind: "modify",
				Scope:      "docs",
				TargetRef:  targetRef,
				Summary:    "edit " + id,
				BaseSHA:    shaHex(orig),
				Patch:      "--- a/" + rel + "\n+++ b/" + rel + "\n@@ -1,2 +1,3 @@\n # Doc\n line1\n+line2\n",
			},
		})
		if err != nil {
			t.Fatalf("propose %s: %v", id, err)
		}
		return *resp.Proposal
	}

	// 1. read_only writable root: #174 refuses new proposals up front at Reflect(propose);
	//    pre-existing proposals (e.g. seeded before root switched to read_only) are flagged
	//    awaiting_human, refused on approve (with & without ApplyWrite), refused on non-human
	//    reject, and rejectable by configured human.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-RO-BLOCKED",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ro:doc.md",
			Summary:    "blocked at propose",
			BaseSHA:    shaHex(orig),
			Patch:      "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line1\n+line2\n",
		},
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#174: expected Reflect(propose) on read_only root to return ErrForbidden, got %v", err)
	}
	rawP1DB, err := sql.Open("sqlite", cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawP1DB.Exec(`
		INSERT INTO proposals (proposal_id, kind, change_kind, scope, target_ref, target_path, base_sha, patch_rev, summary, rationale, payload_json, status, created_by, created_at)
		VALUES ('P-RO-1', 'file_patch', 'modify', 'docs', 'ro:doc.md', 'doc.md', ?, 1, 'pre-existing ro', 'test', ?, 'pending', 'worker-1', '2026-12-01T00:00:00Z')`,
		shaHex(orig), `{"patch":"--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line1\n+line2\n"}`,
	); err != nil {
		_ = rawP1DB.Close()
		t.Fatal(err)
	}
	_ = rawP1DB.Close()

	// Verify diagnose flags pre-existing read_only AND pr_only proposals as awaiting_human (#174).
	pPR := makeProp("P-PR-1", "pr:doc.md", "doc.md")
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals"}})
	if err != nil {
		t.Fatal(err)
	}
	byDiag := map[string]memory.Proposal{}
	for _, dp := range diag.PendingProposals {
		byDiag[dp.ProposalID] = dp
	}
	if !byDiag["P-RO-1"].AwaitingHuman || !byDiag[pPR.ProposalID].AwaitingHuman {
		t.Fatalf("#174: expected both read_only and pr_only proposals flagged awaiting_human, got ro=%+v pr=%+v", byDiag["P-RO-1"], byDiag[pPR.ProposalID])
	}

	for _, applyW := range []bool{false, true} {
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-RO-1", Decision: "approve", ApplyWrite: applyW, Actor: "alice-op",
		}); err == nil {
			t.Fatalf("P1: read_only root allowed approve (apply_write=%v)", applyW)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(roDir, "doc.md")); string(got) != orig {
		t.Fatalf("P1: read_only file was modified: %q", string(got))
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-RO-1", Decision: "reject", Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("P1: read_only root allowed non-human reject")
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-RO-1", Decision: "reject", Actor: "alice-op",
	}); err != nil || res.Status != "rejected" {
		t.Fatalf("P1: read_only root should allow human reject, got err=%v res=%+v", err, res)
	}

	// 2. pr_only writable root: refuses ApplyWrite=true even for configured human;
	//    refuses approve by non-human; allows approve (ApplyWrite=false) by configured human.
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPR.ProposalID, Decision: "approve", ApplyWrite: true, Actor: "alice-op",
	}); err == nil {
		t.Fatalf("P1: pr_only root allowed ApplyWrite=true")
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPR.ProposalID, Decision: "approve", ApplyWrite: false, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("P1: pr_only root allowed non-human approve")
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pPR.ProposalID, Decision: "approve", ApplyWrite: false, Actor: "alice-op",
	}); err != nil || res.Status != "approved" {
		t.Fatalf("P1: pr_only root should allow human approve without ApplyWrite, got err=%v res=%+v", err, res)
	}
	if got, _ := os.ReadFile(filepath.Join(prDir, "doc.md")); string(got) != orig {
		t.Fatalf("P1: pr_only file was modified on disk: %q", string(got))
	}

	// 3. human_review: refuses guardian-agent; allows alice-op approve+apply & revert.
	pHR := makeProp("P-HR-1", "hr:doc.md", "doc.md")
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pHR.ProposalID, Decision: "approve", ApplyWrite: true, Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("P1: human_review allowed guardian-agent")
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pHR.ProposalID, Decision: "approve", ApplyWrite: true, Actor: "alice-op",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("P1: human_review apply by human failed: err=%v res=%+v", err, res)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pHR.ProposalID, Decision: "revert", Actor: "alice-op",
	}); err != nil || res.Status != "reverted" {
		t.Fatalf("P1: human_review revert by human failed: err=%v res=%+v", err, res)
	}

	// 4. auto: refuses adapter-default actor; allows explicit non-default actor (auto-applies + reverts).
	pAuto := makeProp("P-AUTO-1", "auto:doc.md", "doc.md")
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pAuto.ProposalID, Decision: "approve", Actor: "cli",
	}); err == nil {
		t.Fatalf("P1: auto root allowed adapter-default actor")
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pAuto.ProposalID, Decision: "approve", Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("P1: auto root approve by explicit actor failed: err=%v res=%+v", err, res)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pAuto.ProposalID, Decision: "revert", Actor: "guardian-agent",
	}); err != nil || res.Status != "reverted" {
		t.Fatalf("P1: auto root revert by explicit actor failed: err=%v res=%+v", err, res)
	}

	// 5. guardian: pinned approve+apply & revert succeed for non-author guardian.
	pG := makeProp("P-G-1", "guard:docs/doc.md", "docs/doc.md")
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pG.ProposalID, Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pG.PatchRev, ExpectedPatchSHA: pG.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("P1: guardian apply failed: err=%v res=%+v", err, res)
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pG.ProposalID, Decision: "revert", Actor: "guardian-agent",
	}); err != nil || res.Status != "reverted" {
		t.Fatalf("P1: guardian revert failed: err=%v res=%+v", err, res)
	}

	// 6. Config validation rejects unknown promotion_policy on load.
	badCfgPath := filepath.Join(tmp, "bad-policy.yaml")
	_ = os.WriteFile(badCfgPath, []byte("version: 1\nwrite_roots:\n  - id: w\n    path: "+hrDir+"\n    promotion_policy: bogus_mode\n"), 0o644)
	if _, err := config.Load(badCfgPath); err == nil {
		t.Fatalf("P1: config.Load should reject unknown promotion_policy")
	}
}

func TestArchReview_P2a_DryRunApproveAndRevertAreStrictlyReadOnly(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	orig := "# Guide\nline1\n"
	docPath := filepath.Join(wsDir, "docs", "guide.md")
	_ = os.WriteFile(docPath, []byte(orig), 0o644)
	polPath := filepath.Join(wsDir, ".sidera-policy.yaml")
	_ = os.WriteFile(polPath, []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
		}}
		return cfg
	}

	// DB1 creates a proposal written to shared Markdown proposal_store.
	eng1, err := engine.Open(ctx, makeCfg("db1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close()

	pResp, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-DRY-RO",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/guide.md",
			Summary:    "dry run test",
			BaseSHA:    shaHex(orig),
			Patch:      "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,3 @@\n # Guide\n line1\n+line2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// DB2 has ZERO proposals in SQLite; dry-run approve must evaluate from Markdown
	// WITHOUT inserting any proposal or audit row into DB2 or modifying Markdown/target!
	db2Path := filepath.Join(tmp, "db2.db")
	eng2, err := engine.Open(ctx, makeCfg("db2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	countRows := func(dbPath, table string) int {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	propMDPath := filepath.Join(storeDir, "proposals", "P-DRY-RO.md")
	mdBefore, err := os.ReadFile(propMDPath)
	if err != nil {
		t.Fatal(err)
	}
	auditBefore := countRows(db2Path, "audit_events")
	propsBefore := countRows(db2Path, "proposals")
	if propsBefore != 0 {
		t.Fatalf("expected 0 proposals in db2 initially, got %d", propsBefore)
	}

	dryApprove, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-DRY-RO",
		Decision:         "approve",
		ApplyWrite:       true,
		DryRun:           true,
		ExpectedPatchRev: pResp.Proposal.PatchRev,
		ExpectedPatchSHA: pResp.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	})
	if err != nil || dryApprove.Status != "dry_run" || dryApprove.Meta["would_status"] != "applied" {
		t.Fatalf("P2a: expected dry-run approve would_status=applied from Markdown, got err=%v res=%+v", err, dryApprove)
	}
	if got := countRows(db2Path, "proposals"); got != 0 {
		t.Fatalf("P2a: approve --dry-run mutated proposals table (count=%d, want 0)", got)
	}
	if got := countRows(db2Path, "audit_events"); got != auditBefore {
		t.Fatalf("P2a: approve --dry-run mutated audit_events (%d -> %d)", auditBefore, got)
	}
	if mdAfter, _ := os.ReadFile(propMDPath); string(mdAfter) != string(mdBefore) {
		t.Fatalf("P2a: approve --dry-run modified proposal Markdown")
	}

	// Also test a refused dry-run (missing allow_protected / self-approval) leaves audit_events unchanged!
	if _, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-DRY-RO",
		Decision:         "approve",
		ApplyWrite:       true,
		DryRun:           true,
		ExpectedPatchRev: pResp.Proposal.PatchRev,
		ExpectedPatchSHA: pResp.Proposal.PatchSHA,
		Actor:            "worker-1", // self-approval -> refused
	}); err == nil {
		t.Fatalf("expected self-approval dry-run refusal")
	}
	if got := countRows(db2Path, "audit_events"); got != auditBefore {
		t.Fatalf("P2a: refused approve --dry-run wrote audit_events (%d -> %d)", auditBefore, got)
	}

	// Now apply live on DB1, then tamper Markdown status back to pending (simulating pending write-back),
	// and verify revert --dry-run on DB1 (stale Markdown) AND DB2 (0 proposals) leaves DB & Markdown untouched!
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-DRY-RO",
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: pResp.Proposal.PatchRev,
		ExpectedPatchSHA: pResp.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("live apply on db1: err=%v res=%+v", err, res)
	}
	appliedMD, _ := os.ReadFile(propMDPath)
	staleMD := strings.Replace(string(appliedMD), "status: applied", "status: pending", 1)
	_ = os.WriteFile(propMDPath, []byte(staleMD), 0o644)

	db1Path := filepath.Join(tmp, "db1.db")
	db1AuditBefore := countRows(db1Path, "audit_events")
	dryRev1, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-DRY-RO",
		Decision:   "revert",
		DryRun:     true,
		Actor:      "guardian-agent",
	})
	if err != nil || dryRev1.Status != "dry_run" || dryRev1.Meta["would_status"] != "reverted" {
		t.Fatalf("P2a: revert --dry-run with pending write-back failed: err=%v res=%+v", err, dryRev1)
	}
	if mdNow, _ := os.ReadFile(propMDPath); string(mdNow) != staleMD {
		t.Fatalf("P2a: revert --dry-run triggered Markdown write-back!")
	}
	if got := countRows(db1Path, "audit_events"); got != db1AuditBefore {
		t.Fatalf("P2a: revert --dry-run wrote audit_events (%d -> %d)", db1AuditBefore, got)
	}

	// Restore applied Markdown and verify revert --dry-run on empty DB2 reads mirror+Markdown without inserting into DB2!
	_ = os.WriteFile(propMDPath, appliedMD, 0o644)
	dryRev2, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-DRY-RO",
		Decision:   "revert",
		DryRun:     true,
		Actor:      "guardian-agent",
	})
	if err != nil || dryRev2.Status != "dry_run" || dryRev2.Meta["would_status"] != "reverted" {
		t.Fatalf("P2a: revert --dry-run on empty db2 failed: err=%v res=%+v", err, dryRev2)
	}
	if got := countRows(db2Path, "proposals"); got != 0 {
		t.Fatalf("P2a: revert --dry-run inserted proposal into empty db2 (count=%d)", got)
	}
	if got := countRows(db2Path, "audit_events"); got != auditBefore {
		t.Fatalf("P2a: revert --dry-run wrote audit_events into db2 (%d -> %d)", auditBefore, got)
	}
}

func TestArchReview_P2b_AppliedElsewhereRefreshesSearchIndexAndRetriesOnFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	orig := "# Legacy Zebra Guide\nUse legacy_zebra_token for old flows.\n"
	docPath := filepath.Join(wsDir, "docs", "guide.md")
	_ = os.WriteFile(docPath, []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, ".sidera-policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
		}}
		return cfg
	}

	engA, err := engine.Open(ctx, makeCfg("hostA.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engB, err := engine.Open(ctx, makeCfg("hostB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()

	// Both hosts index the initial file.
	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// Host A proposes and applies a patch replacing title & body text.
	pResp, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-ELSEWHERE",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/guide.md",
			Summary:    "Replace zebra with falcon",
			BaseSHA:    shaHex(orig),
			Patch: "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,2 @@\n-# Legacy Zebra Guide\n-Use legacy_zebra_token for old flows.\n+# Modern Falcon Guide\n+Use modern_falcon_token for new flows.\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID:       "P-ELSEWHERE",
		Decision:         "approve",
		ApplyWrite:       true,
		ExpectedPatchRev: pResp.Proposal.PatchRev,
		ExpectedPatchSHA: pResp.Proposal.PatchSHA,
		Actor:            "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("hostA apply failed: err=%v res=%+v", err, res)
	}

	// Inject a transient update failure on Host B's DB BEFORE sync_proposals so both
	// sync_proposals and check_drift hit the failure path without advancing content_hash.
	hostBDB, err := sql.Open("sqlite", filepath.Join(tmp, "hostB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer hostBDB.Close()
	if _, err := hostBDB.Exec(`CREATE TRIGGER fail_target_update BEFORE UPDATE ON knowledge_targets BEGIN SELECT RAISE(ABORT, 'simulated reindex failure'); END;`); err != nil {
		t.Fatal(err)
	}

	// Host B syncs proposals/snapshots from shared proposal_store.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	failedDrift, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(failedDrift.Drift) != 1 || failedDrift.Drift[0].Kind != "modified" || !strings.Contains(failedDrift.Drift[0].Error, "applied_elsewhere reindex failed") {
		t.Fatalf("P2b: expected failed reindex to report modified with error, got %+v", failedDrift.Drift)
	}
	var hashAfterFail string
	if err := hostBDB.QueryRow(`SELECT content_hash FROM knowledge_targets WHERE root_id = 'ws' AND rel_path = 'docs/guide.md'`).Scan(&hashAfterFail); err != nil {
		t.Fatal(err)
	}
	if hashAfterFail != shaHex(orig) {
		t.Fatalf("P2b: content_hash must remain old hash on reindex failure (got %s, want %s)", hashAfterFail, shaHex(orig))
	}

	// Remove the transient failure; next check_drift must retry, report applied_elsewhere,
	// AND refresh title/body/FTS5 so Recall finds the new content and drops the old text!
	if _, err := hostBDB.Exec(`DROP TRIGGER fail_target_update;`); err != nil {
		t.Fatal(err)
	}
	driftResp, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(driftResp.Drift) != 1 || driftResp.Drift[0].Kind != "applied_elsewhere" {
		t.Fatalf("P2b: expected applied_elsewhere on retry, got %+v", driftResp.Drift)
	}

	// Follow-up check_drift must now be completely clean.
	cleanDrift, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cleanDrift.Drift) != 0 {
		t.Fatalf("P2b: expected zero drift after reindex, got %+v", cleanDrift.Drift)
	}

	// Recall on Host B must find the new text/title and NOT the removed text!
	hitNew, err := engB.Recall(ctx, memory.RecallRequest{Query: "modern_falcon_token", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hitNew.Targets) != 1 || hitNew.Targets[0].Title != "Modern Falcon Guide" {
		t.Fatalf("P2b: expected Recall to match refreshed title & body, got %+v", hitNew.Targets)
	}
	hitOld, err := engB.Recall(ctx, memory.RecallRequest{Query: "legacy_zebra_token", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hitOld.Targets) != 0 {
		t.Fatalf("P2b: expected removed token to vanish from FTS index, got %+v", hitOld.Targets)
	}
}

func TestArchReview_QuorumAndEvidenceRemoved(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)

	// 1. config.Load MUST reject promotion_policy: quorum, lifecycle.quorum_live_apply, and proposal_store.evidence_subdir.
	badQuorumPolicyCfg := filepath.Join(tmp, "quorum-policy.yaml")
	_ = os.WriteFile(badQuorumPolicyCfg, []byte("version: 1\nwrite_roots:\n  - id: w\n    path: "+wsDir+"\n    promotion_policy: quorum\n"), 0o644)
	if _, err := config.Load(badQuorumPolicyCfg); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("expected config.Load to reject promotion_policy: quorum with ErrInvalidInput, got %v", err)
	}

	badQuorumFlagCfg := filepath.Join(tmp, "quorum-flag.yaml")
	_ = os.WriteFile(badQuorumFlagCfg, []byte("version: 1\nlifecycle:\n  quorum_live_apply: false\n"), 0o644)
	if _, err := config.Load(badQuorumFlagCfg); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "quorum_live_apply") {
		t.Fatalf("expected config.Load to reject lifecycle.quorum_live_apply as unknown field, got %v", err)
	}

	badEvSubdirCfg := filepath.Join(tmp, "ev-subdir.yaml")
	_ = os.WriteFile(badEvSubdirCfg, []byte("version: 1\nproposal_store:\n  evidence_subdir: evidence\n"), 0o644)
	if _, err := config.Load(badEvSubdirCfg); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "evidence_subdir") {
		t.Fatalf("expected config.Load to reject proposal_store.evidence_subdir as unknown field, got %v", err)
	}

	// 2. LoadPolicy MUST reject all removed quorum YAML fields via KnownFields.
	for name, body := range map[string]string{
		"quorum":                  "risk_classes:\n  t1:\n    quorum: 1\n",
		"require_verified":        "risk_classes:\n  t1:\n    require_verified: 0\n",
		"cooldown_days":           "risk_classes:\n  t1:\n    cooldown_days: 7\n",
		"min_distinct_task_types": "risk_classes:\n  t1:\n    min_distinct_task_types: 2\n",
		"rolling_window_days":     "rolling_window_days: 30\n",
		"objection_timeout_days":  "objection_timeout_days: 14\n",
	} {
		pPath := filepath.Join(wsDir, "bad-"+name+".yaml")
		_ = os.WriteFile(pPath, []byte(body), 0o644)
		if _, err := engine.LoadPolicy(wsDir, filepath.Base(pPath)); !errors.Is(err, memory.ErrInvalidInput) {
			t.Fatalf("expected LoadPolicy to reject removed field %q with ErrInvalidInput, got %v", name, err)
		}
	}

	// 3. Fresh v7 DB rejects 'quorum' in SQLite CHECK, omits proposal_evidence, and rejects removed modes/views.
	dbPath := filepath.Join(tmp, "clean-v7.db")
	initCfg := config.Default()
	initCfg.Database.Path = dbPath
	initCfg.Governance.HumanActors = []string{"alice-op"}
	initCfg.ProposalStore.Dir = storeDir
	eng, err := engine.Open(ctx, initCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "register_root", Actor: "alice-op",
		Root: &memory.RootSpec{RootID: "q", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "quorum"},
	}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("expected register_root quorum -> ErrInvalidInput, got %v", err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("expected mode=settle_quorum -> ErrInvalidInput, got %v", err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "evidence"}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("expected reflect mode=evidence -> ErrInvalidInput, got %v", err)
	}
	if _, err := eng.Catalog(ctx, memory.CatalogRequest{View: "evidence"}); err == nil {
		t.Fatalf("expected catalog view=evidence to fail")
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`
		INSERT INTO knowledge_roots (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at)
		VALUES ('legacy-q', ?, 'read_write', 'knowledge', 'quorum', '', '[]', 'runtime', 'active', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z')`,
		wsDir,
	); err == nil {
		t.Fatalf("expected v7 SQLite CHECK constraint to reject 'quorum'")
	}
	var evTbl int
	_ = rawDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='proposal_evidence'`).Scan(&evTbl)
	if evTbl != 0 {
		t.Fatalf("expected v7 schema to omit proposal_evidence table")
	}
}

func TestReReview_P1_LegacyMarkdownDestinationPreservedAndAmbiguityQuarantined(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	legDir := filepath.Join(tmp, "legacy-ws")
	guardDir := filepath.Join(tmp, "guard-ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(legDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(guardDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)

	orig := "# Guide\nv1\n"
	_ = os.WriteFile(filepath.Join(legDir, "docs", "a.md"), []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(guardDir, "docs", "a.md"), []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(guardDir, "policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

	dbPath := filepath.Join(tmp, "p1-dest.db")
	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.ProposalStore.Dir = storeDir
	cfg.WriteRoots = []config.RootConfig{{
		ID: "guard-ws", Path: guardDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = eng.Close()

	// Seed a legacy human_review root + DB proposal pointing to legacy-q:docs/a.md,
	// while Markdown on disk omits target_ref/root_id (only target_path: docs/a.md).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	patch := "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Guide\n-v1\n+v2\n"
	if _, err := rawDB.Exec(`
		INSERT INTO knowledge_roots (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at)
		VALUES ('legacy-q', ?, 'read_write', 'knowledge', 'human_review', '', '[]', 'runtime', 'active', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z')`, legDir); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		INSERT INTO proposals (proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path, base_sha, patch_rev, summary, rationale, payload_json, status, created_by, created_at)
		VALUES ('P-LEG-OMIT', 'file_patch', 'modify', 'tier1_doc', 'docs', 'legacy-q:docs/a.md', 'docs/a.md', ?, 1, 'legacy omit root', 'test', ?, 'pending', 'worker-1', '2026-11-01T00:00:00Z')`,
		shaHex(orig), `{"patch":"--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Guide\n-v1\n+v2\n"}`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// Write root-omitted Markdown for P-LEG-OMIT AND a brand-new root-omitted Markdown P-AMBIG (no DB row).
	makeOmitMD := func(id string) string {
		return "---\nid: " + id + "\nkind: modify\nrisk_class: tier1_doc\ntarget_path: docs/a.md\nbase_sha: " + shaHex(orig) + "\npatch_rev: 1\nstatus: pending\ncreated_by: worker-1\ncreated: 2026-11-01T00:00:00Z\n---\n\n## Problem\n\nomit root\n\n## Patch (rev 1)\n\n```diff\n" + patch + "```\n"
	}
	_ = os.WriteFile(filepath.Join(storeDir, "proposals", "P-LEG-OMIT.md"), []byte(makeOmitMD("P-LEG-OMIT")), 0o644)
	_ = os.WriteFile(filepath.Join(storeDir, "proposals", "P-AMBIG.md"), []byte(makeOmitMD("P-AMBIG")), 0o644)

	// Add a second writable root so unambiguousWriteRootID returns "".
	hrDir := filepath.Join(tmp, "hr-ws")
	_ = os.MkdirAll(hrDir, 0o755)
	cfg.WriteRoots = append(cfg.WriteRoots, config.RootConfig{
		ID: "hr-ws", Path: hrDir, AccessMode: "read_write", PromotionPolicy: "human_review",
	})
	eng2, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.Proposal{}
	for _, p := range cat.Proposals {
		byID[p.ProposalID] = p
	}
	// 1. P-LEG-OMIT MUST keep legacy-q:docs/a.md (NEVER jump to guard-ws:docs/a.md!).
	if got := byID["P-LEG-OMIT"].TargetRef; got != "legacy-q:docs/a.md" {
		t.Fatalf("P1: legacy root-omitted proposal jumped destination: got %q, want legacy-q:docs/a.md", got)
	}
	// 2. P-AMBIG (no DB row + multiple writable roots) MUST be quarantined as malformed_source!
	if _, ok := byID["P-AMBIG"].Payload["_malformed_source"]; !ok {
		t.Fatalf("P1: ambiguous root-omitted Markdown must be quarantined, got %+v", byID["P-AMBIG"])
	}
	if _, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-AMBIG", Decision: "approve", ApplyWrite: true, Actor: "alice-op",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("P1: expected quarantined ambiguous proposal to be refused, got %v", err)
	}

	// 3. Changing destination target_ref on an existing proposal at the SAME patch_rev
	//    MUST clear approvals and quarantine it; bumping patch_rev clears quarantine for fresh review!
	pMove, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-DEST-SWAP",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "tier1_doc",
			Scope:      "docs",
			TargetRef:  "guard-ws:docs/a.md",
			Summary:    "dest swap test",
			BaseSHA:    shaHex(orig),
			Patch:      patch,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-DEST-SWAP", Decision: "approve", ApplyWrite: false,
		ExpectedPatchRev: pMove.Proposal.PatchRev, ExpectedPatchSHA: pMove.Proposal.PatchSHA, Actor: "alice-op",
	}); err != nil {
		t.Fatal(err)
	}
	swapPath := filepath.Join(storeDir, "proposals", "P-DEST-SWAP.md")
	swapRaw, _ := os.ReadFile(swapPath)
	// Swap target_ref to hr-ws:docs/a.md WITHOUT bumping patch_rev!
	swappedSameRev := strings.Replace(string(swapRaw), "target_ref: guard-ws:docs/a.md", "target_ref: hr-ws:docs/a.md", 1)
	_ = os.WriteFile(swapPath, []byte(swappedSameRev), 0o644)
	// Arch P1: Sync THREE times + run dry-run preview -> MUST preserve guard-ws:docs/a.md
	// and remain quarantined across every repeated sync until patch_rev is incremented!
	for syncPass := 1; syncPass <= 3; syncPass++ {
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
			t.Fatalf("sync pass %d: %v", syncPass, err)
		}
		catSwap, _ := eng2.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
		var pSwapped memory.Proposal
		for _, p := range catSwap.Proposals {
			if p.ProposalID == "P-DEST-SWAP" {
				pSwapped = p
			}
		}
		if pSwapped.TargetRef != "guard-ws:docs/a.md" {
			t.Fatalf("P1 pass %d: prior reviewed destination must be preserved while quarantined, got %q", syncPass, pSwapped.TargetRef)
		}
		if pSwapped.Status != "pending" || pSwapped.ApprovedPatchRev != 0 {
			t.Fatalf("P1 pass %d: destination change at same rev must clear approval, got status=%q appRev=%d", syncPass, pSwapped.Status, pSwapped.ApprovedPatchRev)
		}
		if _, ok := pSwapped.Payload["_malformed_source"]; !ok {
			t.Fatalf("P1 pass %d: destination change at same rev must stay quarantined across repeated syncs, got %+v", syncPass, pSwapped)
		}
		if _, err := eng2.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-DEST-SWAP", Decision: "approve", ApplyWrite: true, DryRun: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pMove.Proposal.PatchSHA, Actor: "alice-op",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("P1 pass %d: dry-run preview must refuse quarantined destination conflict, got %v", syncPass, err)
		}
	}
	// Now bump patch_rev to 2 -> quarantine clears and proposal enters pending review cleanly!
	swappedNewRev := strings.Replace(swappedSameRev, "patch_rev: 1", "patch_rev: 2", 1)
	_ = os.WriteFile(swapPath, []byte(swappedNewRev), 0o644)
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	catSwap2, _ := eng2.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	for _, p := range catSwap2.Proposals {
		if p.ProposalID == "P-DEST-SWAP" {
			if p.Status != "pending" || p.PatchRev != 2 {
				t.Fatalf("P1: bumped rev after dest change should be pending rev 2, got %+v", p)
			}
			if _, mal := p.Payload["_malformed_source"]; mal {
				t.Fatalf("P1: bumped rev should clear same-rev destination quarantine, got %+v", p.Payload)
			}
		}
	}
}

func TestReReview_P2b_EngineUpsertTargetPromotionPolicyGated(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "doc.md"), []byte("# Doc\nbody\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "pol-gate.db")
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "human_review",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Non-curation worker actor MUST be forbidden from mutating target promotion_policy.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "doc.md", PromotionPolicy: "auto", Actor: "worker-1",
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("P2b: expected worker upsert_target(promotion_policy) -> ErrForbidden, got %v", err)
	}
	// Guardian/human actor succeeds.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "doc.md", PromotionPolicy: "human_review", Actor: "guardian-agent",
	}); err != nil {
		t.Fatalf("P2b: expected guardian upsert_target(promotion_policy) to succeed, got %v", err)
	}
}

func TestRound9_172And173_SnapshotRevBindingAndDryRunLiveParity(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	origX := "# Doc\nsection1: a\nsection2: x\n"
	afterQ := "# Doc\nsection1: a-from-Q\nsection2: x\n"
	docPath := filepath.Join(wsDir, "docs", "doc.md")
	_ = os.WriteFile(docPath, []byte(afterQ), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

	makeCfg := func(dbName string, live bool) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = live
		cfg.ProposalStore.Dir = storeDir
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	// #172: Simulate killed rev1 mirror left in snapshots/P-REV--rev1.json (pre=origX),
	// followed by Q changing section1 -> afterQ, followed by SUPERSEDE P-REV to rev 2 and applying rev 2!
	eng1, err := engine.Open(ctx, makeCfg("db1.db", true))
	if err != nil {
		t.Fatal(err)
	}
	p1, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-REV",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "tier1_doc",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			BaseSHA:    shaHex(origX),
			Summary:    "rev 1",
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,3 +1,3 @@\n # Doc\n section1: a\n-section2: x\n+section2: y1\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Plant killed rev1 snapshot mirror on disk.
	rev1Mirror := `{"snapshot_id":"snap_killed_rev1","proposal_id":"P-REV","patch_rev":1,"patch_sha":"` + p1.Proposal.PatchSHA + `","root_id":"ws","rel_path":"docs/doc.md","existed":true,"pre_sha":"` + shaHex(origX) + `","post_sha":"` + shaHex("# Doc\nsection1: a\nsection2: y1\n") + `","pre_content_b64":"` + "IyBEb2MKc2VjdGlvbjE6IGEKc2VjdGlvbjI6IHgK" + `","created_at":"2026-11-01T00:00:00Z"}`
	_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-REV--rev1.json"), []byte(rev1Mirror), 0o644)

	// SUPERSEDE to rev 2 against afterQ and apply live.
	p2, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-REV",
			BaseSHA:          shaHex(afterQ),
			Summary:          "rev 2 after Q",
			Patch:            "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,3 +1,3 @@\n # Doc\n section1: a-from-Q\n-section2: x\n+section2: y2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REV", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: p2.Proposal.PatchRev, ExpectedPatchSHA: p2.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("apply rev 2: err=%v res=%+v", err, res)
	}
	_ = eng1.Close()

	// Rebuild on fresh DB2 (has ZERO rows initially, snapshots dir has BOTH rev1 and rev2!).
	// First check #173c: guardian revert --dry-run with guardian_live_apply=false sets live_apply_blocked=true!
	engNoLive, err := engine.Open(ctx, makeCfg("db2-nolive.db", false))
	if err != nil {
		t.Fatal(err)
	}
	dryNoLive, err := engNoLive.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REV", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dryNoLive.Status != "dry_run" || dryNoLive.Meta["live_apply_blocked"] != true {
		t.Fatalf("#173c: expected revert --dry-run with guardian_live_apply=false to set live_apply_blocked=true, got err=%v res=%+v", err, dryNoLive)
	}
	_ = engNoLive.Close()

	// Now on fresh DB3 with live enabled: BOTH dry-run AND live revert MUST bind to rev 2 and restore afterQ (preserving Q's edit)!
	engRebuilt, err := engine.Open(ctx, makeCfg("db3-rebuilt.db", true))
	if err != nil {
		t.Fatal(err)
	}
	defer engRebuilt.Close()
	dryRev, err := engRebuilt.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REV", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dryRev.Meta["restore_sha"] != shaHex(afterQ) {
		t.Fatalf("#172: expected dry-run revert to bind rev2 mirror (restore_sha=%s), got err=%v res=%+v", shaHex(afterQ), err, dryRev)
	}
	liveRev, err := engRebuilt.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REV", Decision: "revert", Actor: "guardian-agent",
	})
	if err != nil || liveRev.Status != "reverted" {
		t.Fatalf("#172: expected live revert on rebuilt DB to bind rev2 mirror (not rev1), got err=%v res=%+v", err, liveRev)
	}
	if got, _ := os.ReadFile(docPath); string(got) != afterQ {
		t.Fatalf("#172: revert clobbered Q's change! got %q, want %q", string(got), afterQ)
	}

	// #173a: Deleted .md on disk -> BOTH dry-run AND live return ErrNotFound!
	_ = os.Remove(filepath.Join(storeDir, "proposals", "P-REV.md"))
	if _, err := engRebuilt.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REV", Decision: "revert", DryRun: true, Force: true, Actor: "alice-op",
	}); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("#173a: expected dry-run on pruned .md to return ErrNotFound, got %v", err)
	}
	if _, err := engRebuilt.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REV", Decision: "revert", Force: true, Actor: "alice-op",
	}); !errors.Is(err, memory.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("#173a: expected live revert on pruned .md to return not found, got %v", err)
	}

	// #173b: Malformed .md with NO DB row -> BOTH dry-run AND live return ErrNotFound for reject & approve!
	_ = os.WriteFile(filepath.Join(storeDir, "proposals", "P-MAL-NOROW.md"), []byte("---\nid: [broken\n---\n"), 0o644)
	for _, dec := range []string{"approve", "reject"} {
		for _, dry := range []bool{true, false} {
			_, err := engRebuilt.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-MAL-NOROW", Decision: dec, DryRun: dry, Actor: "alice-op",
			})
			if !errors.Is(err, memory.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("#173b: expected ErrNotFound for %s (dry=%v) on malformed .md with no DB row, got %v", dec, dry, err)
			}
		}
	}
}

func TestReReview_P3_And_176_RecomputeFailureRetriesAndMissingOverlayPreservesCuration(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	origGuide := "# Guide\nPlain guide without links.\n"
	targetDoc := "# Target Doc\nReferenced destination.\n"
	guidePath := filepath.Join(wsDir, "docs", "guide.md")
	_ = os.WriteFile(guidePath, []byte(origGuide), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "target.md"), []byte(targetDoc), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, ".sidera-policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	makeCfg := func(dbName, curName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Curation.File = filepath.Join(tmp, curName)
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
		}}
		return cfg
	}

	engA, err := engine.Open(ctx, makeCfg("hostA.db", "curA.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	engB, err := engine.Open(ctx, makeCfg("hostB.db", "curB.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()

	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// #176: Curate ws:docs/guide.md on Host B, then delete curB.yaml on disk BEFORE applied_elsewhere reindex!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "docs/guide.md", Actor: "guardian-agent",
		Role: "domain", Aliases: []string{"router-guide-alias"}, EnrichedSummary: "Curated summary",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(tmp, "curB.yaml")); err != nil {
		t.Fatal(err)
	}

	// Host A applies a patch that adds a markdown link to docs/target.md.
	pResp, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-LINK-P3",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/guide.md",
			Summary:    "Link to target.md",
			BaseSHA:    shaHex(origGuide),
			Patch:      "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,2 @@\n # Guide\n-Plain guide without links.\n+See [Target](target.md) for details.\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-LINK-P3", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pResp.Proposal.PatchRev, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("hostA apply failed: err=%v res=%+v", err, res)
	}

	// P3: Inject a failure ONLY in the SECOND transaction (knowledge_links insert inside recomputeSingleTargetAndFamily)!
	hostBDB, err := sql.Open("sqlite", filepath.Join(tmp, "hostB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer hostBDB.Close()
	if _, err := hostBDB.Exec(`CREATE TRIGGER fail_links_insert BEFORE INSERT ON knowledge_links BEGIN SELECT RAISE(ABORT, 'simulated link recompute failure'); END;`); err != nil {
		t.Fatal(err)
	}

	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	dFail, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dFail.Drift) != 1 || dFail.Drift[0].Kind != "modified" || !strings.Contains(dFail.Drift[0].Error, "recompute links and family") {
		t.Fatalf("P3: expected recompute failure to report modified with error, got %+v", dFail.Drift)
	}
	var hashAfterFail string
	_ = hostBDB.QueryRow(`SELECT content_hash FROM knowledge_targets WHERE target_key = 'ws:docs/guide.md'`).Scan(&hashAfterFail)
	if hashAfterFail != shaHex(origGuide) {
		t.Fatalf("P3: content_hash must roll back to old hash so next check_drift retries (got %s, want %s)", hashAfterFail, shaHex(origGuide))
	}

	// Drop failure trigger -> next check_drift retries, repairs links + inlink_count, AND preserves curated columns despite missing curB.yaml (#176)!
	if _, err := hostBDB.Exec(`DROP TRIGGER fail_links_insert;`); err != nil {
		t.Fatal(err)
	}
	dRetry, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dRetry.Drift) != 1 || dRetry.Drift[0].Kind != "applied_elsewhere" {
		t.Fatalf("P3: expected applied_elsewhere on retry after link failure cleared, got %+v", dRetry.Drift)
	}
	var inlinks int
	_ = hostBDB.QueryRow(`SELECT inlink_count FROM knowledge_targets WHERE target_key = 'ws:docs/target.md'`).Scan(&inlinks)
	if inlinks != 1 {
		t.Fatalf("P3: expected target.md inlink_count=1 after retry, got %d", inlinks)
	}
	catB, err := engB.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	var guideTgt *memory.TargetSummary
	for i := range catB.Targets {
		if catB.Targets[i].TargetKey == "ws:docs/guide.md" {
			guideTgt = &catB.Targets[i]
		}
	}
	if guideTgt == nil || guideTgt.Role != "domain" || guideTgt.EnrichedSummary != "Curated summary" || len(guideTgt.Aliases) != 1 || guideTgt.Aliases[0] != "router-guide-alias" {
		t.Fatalf("#176: missing curation.yaml during applied_elsewhere reindex wiped curated SQLite columns! got %+v", guideTgt)
	}
}

func TestRound8_169_MissingOverlayPrefersLiveSQLiteWhenUnchangedAndAuditsRenameRewrites(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "alpha.md"), []byte("# Alpha\nUnchanged body.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "beta.md"), []byte("# Beta\nHand-removed curation test.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "old.md"), []byte("# Old\nSuperseded doc.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "v1.md"), []byte("# V1\nHead v1.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "v2.md"), []byte("# V2\nHead v2.\n"), 0o644)

	curPath := filepath.Join(tmp, "curation.yaml")
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Curation.File = curPath
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	// Local curate on alpha (v1), beta (to be hand-removed), v1 (to be renamed), and old (superseded by v1).
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "alpha.md", Actor: "guardian-agent",
		Aliases: []string{"old-local-alias"}, Role: "reference",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "beta.md", Actor: "guardian-agent",
		Aliases: []string{"temp-alias"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "v1.md", Actor: "guardian-agent",
		CanonicalStatus: "canonical",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "old.md", Actor: "guardian-agent",
		CanonicalStatus: "superseded", SupersededBy: "ws:v1.md",
	}); err != nil {
		t.Fatal(err)
	}

	// Rename curation v1.md -> v2.md; this rewrites old.md's superseded_by to ws:v2.md and MUST audit it!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "rename_curation", RootID: "ws", RelPath: "v1.md", RenameTo: "v2.md", Actor: "guardian-agent",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate multi-machine / hand edit to shared curation.yaml:
	// - alpha.md updated to newer alias "peer-synced-alias" and role "domain"
	// - beta.md hand-removed from curation.yaml
	rawCur, err := os.ReadFile(curPath)
	if err != nil {
		t.Fatal(err)
	}
	editedCur := strings.ReplaceAll(string(rawCur), "old-local-alias", "peer-synced-alias")
	editedCur = strings.ReplaceAll(editedCur, "role: reference", "role: domain")
	// Remove ws:beta.md block cleanly by rewriting via Discover? Better: construct clean YAML keeping alpha, v2, old.
	_ = editedCur
	updatedYAML := `version: 1
targets:
  ws:alpha.md:
    role: domain
    aliases:
      - peer-synced-alias
  ws:v2.md:
    canonical_status: canonical
  ws:old.md:
    canonical_status: superseded
    superseded_by: ws:v2.md
`
	if err := os.WriteFile(curPath, []byte(updatedYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	// Crawl so SQLite absorbs the multi-machine / hand-edited curation.yaml!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// Also edit old.md on disk (fileChanged=true) to verify the audited target.curation_update survives even after a file edit!
	_ = os.WriteFile(filepath.Join(wsDir, "old.md"), []byte("# Old Edited\nEdited body.\n"), 0o644)

	// Now delete curation.yaml and run presaturate to trigger missing-overlay rebuild!
	if err := os.Remove(curPath); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]memory.TargetSummary{}
	for _, tgt := range cat.Targets {
		byKey[tgt.TargetKey] = tgt
	}
	// 1. alpha.md (unchanged on disk) MUST keep newer multi-machine alias & role, NOT stale local audit!
	if byKey["ws:alpha.md"].Role != "domain" || len(byKey["ws:alpha.md"].Aliases) != 1 || byKey["ws:alpha.md"].Aliases[0] != "peer-synced-alias" {
		t.Fatalf("#169: alpha.md rolled back to stale local audit! got %+v", byKey["ws:alpha.md"])
	}
	// 2. beta.md (hand-removed before crawl) MUST NOT be resurrected from stale local audit!
	if len(byKey["ws:beta.md"].Aliases) != 0 {
		t.Fatalf("#169: beta.md was resurrected from stale local audit! got %+v", byKey["ws:beta.md"])
	}
	// 3. old.md (file edited + superseded_by rewritten by rename_curation) MUST preserve ws:v2.md (not stale ws:v1.md) AND pick up new title!
	if byKey["ws:old.md"].SupersededBy != "ws:v2.md" || byKey["ws:old.md"].Title != "Old Edited" {
		t.Fatalf("#169: old.md failed to preserve rewritten superseded_by or new title: got %+v", byKey["ws:old.md"])
	}
}

func TestRound8_170_RecallTargetKeyRootScoping(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	spaceDir := filepath.Join(tmp, "space")
	otherDir := filepath.Join(tmp, "other")
	_ = os.MkdirAll(filepath.Join(spaceDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(otherDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(spaceDir, "docs", "deploy.md"), []byte("# Old Space Deploy\nLegacy deploy steps.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "docs", "deploy-v2.md"), []byte("# Space Deploy V2\nCurrent space deploy steps.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(otherDir, "docs", "deploy.md"), []byte("# Other Deploy\nOther root deploy steps.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "notes.md"), []byte("# Space Notes\nRoot-level space notes.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(otherDir, "notes.md"), []byte("# Other Notes\nRoot-level other notes.\n"), 0o644)

	// #182 + #193 + #196: Also test:
	// - dotted root_id (my.kb) whose notes/alpha.md ALSO exists in another root (other:notes/alpha.md)
	// - unique bare filename inside a root (space:ntfy-token-rotation.md)
	// - a registered root named "file" so "file:docs/deploy.md" falls back to docs/deploy.md across all roots
	dotDir := filepath.Join(tmp, "dot-workspace")
	fileRootDir := filepath.Join(tmp, "file-root")
	_ = os.MkdirAll(filepath.Join(dotDir, "notes"), 0o755)
	_ = os.MkdirAll(filepath.Join(otherDir, "notes"), 0o755)
	_ = os.MkdirAll(filepath.Join(fileRootDir, "notes"), 0o755)
	_ = os.WriteFile(filepath.Join(dotDir, "notes", "alpha.md"), []byte("# Alpha Note\nDotted root ID target.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(otherDir, "notes", "alpha.md"), []byte("# Other Alpha Note\nSame rel_path in another root.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "docs", "ntfy-token-rotation.md"), []byte("# Ntfy Token Rotation\nRotate ntfy token.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(fileRootDir, "notes", "charlie.md"), []byte("# Charlie\nUnrelated file root doc.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{
		{ID: "space", Path: spaceDir, AccessMode: "scan_only"},
		{ID: "other", Path: otherDir, AccessMode: "scan_only"},
		{ID: "my.kb", Path: dotDir, AccessMode: "scan_only"},
		{ID: "file", Path: fileRootDir, AccessMode: "scan_only"},
	}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "space", RelPath: "docs/deploy.md", Actor: "guardian-agent",
		CanonicalStatus: "superseded", SupersededBy: "space:docs/deploy-v2.md",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Registered root ID "other:docs/deploy.md" MUST return other:docs/deploy.md Top-1 and MUST NOT leak retired space:docs/deploy.md!
	rOther, err := eng.Recall(ctx, memory.RecallRequest{Query: "other:docs/deploy.md", Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rOther.Targets) == 0 || rOther.Targets[0].TargetKey != "other:docs/deploy.md" || rOther.Targets[0].ScoreBreakdown.Relevance < 2.0 {
		t.Fatalf("#170: expected other:docs/deploy.md exact match Top-1, got %+v", rOther.Targets)
	}
	for _, tgt := range rOther.Targets {
		if tgt.TargetKey == "space:docs/deploy.md" {
			t.Fatalf("#170: retired space:docs/deploy.md leaked into target_key query for other:docs/deploy.md: %+v", rOther.Targets)
		}
	}

	// 2. Querying root-level "other:notes.md" MUST match ONLY other:notes.md at exact-file relevance!
	rRootLevel, err := eng.Recall(ctx, memory.RecallRequest{Query: "other:notes.md", Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rRootLevel.Targets) == 0 || rRootLevel.Targets[0].TargetKey != "other:notes.md" || rRootLevel.Targets[0].ScoreBreakdown.Relevance < 2.0 {
		t.Fatalf("#170: expected other:notes.md exact match Top-1, got %+v", rRootLevel.Targets)
	}
	for _, tgt := range rRootLevel.Targets {
		if tgt.TargetKey == "space:notes.md" && tgt.ScoreBreakdown != nil && tgt.ScoreBreakdown.Relevance >= 2.0 {
			t.Fatalf("#170: space:notes.md falsely got exact-file boost for other:notes.md")
		}
	}

	// 3. #182 + #196: Dotted registered root ID "my.kb:notes/alpha.md" MUST get exact-path
	//    score (2.5) AND MUST NOT exact-boost other:notes/alpha.md (same rel_path in another root)!
	rDot, err := eng.Recall(ctx, memory.RecallRequest{Query: "my.kb:notes/alpha.md", Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rDot.Targets) == 0 || rDot.Targets[0].TargetKey != "my.kb:notes/alpha.md" || rDot.Targets[0].ScoreBreakdown.Relevance < 2.0 {
		t.Fatalf("#182: expected my.kb:notes/alpha.md exact-path score >=2.0, got %+v", rDot.Targets)
	}
	for _, tgt := range rDot.Targets {
		if tgt.TargetKey == "other:notes/alpha.md" && tgt.ScoreBreakdown != nil && tgt.ScoreBreakdown.Relevance >= 2.0 {
			t.Fatalf("#196/#182: other:notes/alpha.md falsely got exact-file boost for my.kb:notes/alpha.md")
		}
	}

	// 3b. #193: Registered root ID + unique bare filename ("space:ntfy-token-rotation.md") MUST score 2.5!
	rRootBare, err := eng.Recall(ctx, memory.RecallRequest{Query: "space:ntfy-token-rotation.md", Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rRootBare.Targets) == 0 || rRootBare.Targets[0].TargetKey != "space:docs/ntfy-token-rotation.md" || rRootBare.Targets[0].ScoreBreakdown.Relevance < 2.0 {
		t.Fatalf("#193: expected space:ntfy-token-rotation.md exact-path score >=2.0, got %+v", rRootBare.Targets)
	}

	// 4. #182: Non-root labels ("path:", "file:", "see:", "Note:", dir basename "dot-workspace:")
	//    MUST drop the label prefix and preserve exact-path matching (including named retired docs!).
	for _, q := range []string{"path:docs/deploy.md", "file:docs/deploy.md", "see:docs/deploy.md", "Note:docs/deploy.md"} {
		rLbl, err := eng.Recall(ctx, memory.RecallRequest{Query: q, Limit: 8, Explain: true, SkipTelemetry: true})
		if err != nil {
			t.Fatal(err)
		}
		foundOther, foundRetired := false, false
		for _, tgt := range rLbl.Targets {
			if tgt.TargetKey == "other:docs/deploy.md" && tgt.ScoreBreakdown != nil && tgt.ScoreBreakdown.Relevance >= 2.0 {
				foundOther = true
			}
			if tgt.TargetKey == "space:docs/deploy.md" && tgt.ScoreBreakdown != nil && tgt.ScoreBreakdown.Relevance >= 2.0 {
				foundRetired = true
			}
		}
		if !foundOther || !foundRetired {
			t.Fatalf("#182: query %q must exact-match both active & named retired docs/deploy.md (got other=%v retired=%v, targets=%+v)", q, foundOther, foundRetired, rLbl.Targets)
		}
	}
	// Label before absolute path ("file:/abs/...") MUST preserve exact abs-path matching!
	absAlpha := filepath.Join(dotDir, "notes", "alpha.md")
	rAbsLbl, err := eng.Recall(ctx, memory.RecallRequest{Query: "file:" + absAlpha, Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rAbsLbl.Targets) == 0 || rAbsLbl.Targets[0].TargetKey != "my.kb:notes/alpha.md" || rAbsLbl.Targets[0].ScoreBreakdown.Relevance < 2.0 {
		t.Fatalf("#182: expected file:%s to exact-match my.kb:notes/alpha.md, got %+v", absAlpha, rAbsLbl.Targets)
	}
	// Root directory basename before ":" ("dot-workspace:notes/alpha.md") MUST also exact-match!
	rDirBase, err := eng.Recall(ctx, memory.RecallRequest{Query: "dot-workspace:notes/alpha.md", Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rDirBase.Targets) == 0 || rDirBase.Targets[0].TargetKey != "my.kb:notes/alpha.md" || rDirBase.Targets[0].ScoreBreakdown.Relevance < 2.0 {
		t.Fatalf("#182: expected dot-workspace:notes/alpha.md to exact-match my.kb:notes/alpha.md, got %+v", rDirBase.Targets)
	}
}

func TestRound8_171_SnapshotMirrorBlockedMessagesAndHumanInspection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	orig := "# Doc\nline 1\n"
	docPath := filepath.Join(wsDir, "docs", "doc.md")
	_ = os.WriteFile(docPath, []byte(orig), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, ".sidera-policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-MIRROR-171",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			Summary:    "Append line 2",
			BaseSHA:    shaHex(orig),
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line 1\n+line 2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a killed write followed by a human edit on top so disk matches NEITHER pre_sha NOR post_sha!
	_ = os.WriteFile(docPath, []byte("# Doc\nline 1\nline 2\nhuman follow-up\n"), 0o644)
	mirrorJSON := `{"snapshot_id":"snap_killed_171","proposal_id":"P-MIRROR-171","patch_rev":1,"patch_sha":"` + pResp.Proposal.PatchSHA + `","root_id":"ws","rel_path":"docs/doc.md","existed":true,"pre_sha":"` + shaHex(orig) + `","post_sha":"` + shaHex("# Doc\nline 1\nline 2\n") + `","pre_content_b64":"IyBEb2MKbGluZSAxCg==","created_at":"2026-11-01T00:00:00Z"}`
	_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-MIRROR-171--rev1.json"), []byte(mirrorJSON), 0o644)

	dryResp, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-MIRROR-171", Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#171 dry-run error: %v", err)
	}
	reason, _ := dryResp.Meta["reason"].(string)
	if dryResp.Meta["would_status"] != "blocked" || !strings.HasPrefix(reason, "human inspection required:") {
		t.Fatalf("#171: expected blocked dry-run reason starting with 'human inspection required:', got %+v", dryResp.Meta)
	}
	if strings.Contains(reason, "killed write is not on disk") {
		t.Fatalf("#171: reason must NOT falsely claim 'killed write is not on disk': %s", reason)
	}
	if !strings.Contains(reason, "may or may not be on disk") {
		t.Fatalf("#171: reason should explain killed write may or may not be on disk: %s", reason)
	}

	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.PendingProposals) != 1 || !diag.PendingProposals[0].AwaitingHuman || !strings.HasPrefix(diag.PendingProposals[0].AwaitingHumanReason, "human inspection required:") {
		t.Fatalf("#171: expected diagnose pending_proposals awaiting_human reason starting with 'human inspection required:', got %+v", diag.PendingProposals)
	}
}

func TestRound9_179_SyncPrunesEvidenceDuplicateAndGuardianGuardMatrix(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "unmatched"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	origDoc := "# Doc\nline 1\n"
	docPath := filepath.Join(wsDir, "docs", "doc.md")
	_ = os.WriteFile(docPath, []byte(origDoc), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "unmatched", "secret.md"), []byte("# Unmatched\nline 1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, ".sidera-policy.yaml"), []byte(`
max_diff_lines_default: 50
risk_classes:
  small_doc:
    max_added_lines: 2
    max_diff_lines: 20
path_rules:
  - glob: "docs/**"
    risk_class: small_doc
  - glob: "unmatched/**"
    deny: true
`), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ProposalStore.Dir = storeDir
	cfg.Governance.HumanActors = []string{"alice-op"}
	cfg.Lifecycle.GuardianLiveApply = true
	cfg.WriteRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// --- Part A: Sync prune of deleted proposal .md ---
	p1, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-SYNC-PRUNE",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			Summary:    "Add one line",
			BaseSHA:    shaHex(origDoc),
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line 1\n+line 2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Delete proposal .md from disk -> sync_proposals MUST prune proposal DB row!
	if err := os.Remove(filepath.Join(storeDir, "proposals", "P-SYNC-PRUNE.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	pCat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pCat.Proposals {
		if p.ProposalID == "P-SYNC-PRUNE" {
			t.Fatalf("#179: deleted proposal .md was not pruned by sync_proposals")
		}
	}

	// --- Part B: Guardian guard matrix ---
	// 1. Default-deny unmatched path (#179/#188): declare a valid risk_class ("small_doc")
	//    so the test genuinely exercises default-deny (fails if default-deny is switched off).
	unmatchedPatch := "--- a/unmatched/secret.md\n+++ b/unmatched/secret.md\n@@ -1,2 +1,3 @@\n # Unmatched\n line 1\n+line 2\n"
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-UNMATCHED",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "small_doc",
			Scope:      "unmatched",
			TargetRef:  "ws:unmatched/secret.md",
			Summary:    "Edit unmatched path",
			BaseSHA:    shaHex("# Unmatched\nline 1\n"),
			Patch:      unmatchedPatch,
		},
	}); !errors.Is(err, memory.ErrForbidden) || !strings.Contains(err.Error(), "policy deny") {
		t.Fatalf("#179/#188: expected policy deny ErrForbidden at propose for denied path, got %v", err)
	}
	unmatchedMD := "---\nproposal_id: P-UNMATCHED-DISK\nkind: file_patch\nchange_kind: modify\nrisk_class: small_doc\nstatus: pending\nscope: unmatched\ntarget_ref: ws:unmatched/secret.md\ntarget_path: unmatched/secret.md\nbase_sha: " + shaHex("# Unmatched\nline 1\n") + "\npatch_rev: 1\ncreated_by: worker-1\n---\n\n## Summary\nUnmatched disk drop\n\n## Patch\n```diff\n" + unmatchedPatch + "```\n"
	_ = os.WriteFile(filepath.Join(storeDir, "proposals", "P-UNMATCHED-DISK.md"), []byte(unmatchedMD), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	pCatUnm, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	var unmSHA string
	for _, p := range pCatUnm.Proposals {
		if p.ProposalID == "P-UNMATCHED-DISK" {
			unmSHA = p.PatchSHA
		}
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-UNMATCHED-DISK", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: unmSHA, Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrForbidden) || !strings.Contains(err.Error(), "policy deny") {
		t.Fatalf("#179/#188: expected policy deny ErrForbidden at Resolve for denied disk proposal, got %v", err)
	}

	// 2. --rev required on guardian root
	pGood, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-GOOD",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			Summary:    "Add line 2",
			BaseSHA:    shaHex(origDoc),
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line 1\n+line 2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-GOOD", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 0, ExpectedPatchSHA: pGood.Proposal.PatchSHA, Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("#179: expected ErrInvalidInput when --rev omitted on guardian root, got %v", err)
	}

	// 3. Missing base_sha on guardian root for existing file
	pNoBase, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-NO-BASE",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			Summary:    "Missing base_sha",
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line 1\n+line 2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-NO-BASE", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pNoBase.Proposal.PatchSHA, Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "missing_base_sha") {
		t.Fatalf("#179: expected missing_base_sha ErrInvalidInput on guardian root, got %v", err)
	}

	// 4. max_added_lines policy limit (small_doc caps max_added_lines=2; patch adds 3 lines)
	pBig, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-MAX-ADDED",
			Kind:       "file_patch",
			ChangeKind: "modify",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			Summary:    "Exceed max_added_lines",
			BaseSHA:    shaHex(origDoc),
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,5 @@\n # Doc\n line 1\n+a\n+b\n+c\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// #219 (Decision 9): max_added_lines emits advisory_notes on dry-run approve without refusing!
	bigDry, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-MAX-ADDED", Decision: "approve", ApplyWrite: true, DryRun: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pBig.Proposal.PatchSHA, Actor: "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#219: expected max_added_lines dry-run approve to succeed with advisory_notes, got %v", err)
	}
	if notes, _ := bigDry.Meta["advisory_notes"].([]string); len(notes) == 0 || !strings.Contains(strings.ToLower(strings.Join(notes, ";")), "max_added_lines") {
		t.Fatalf("#219: expected max_added_lines in advisory_notes, got meta=%+v", bigDry.Meta)
	}

	// 5. approved pin invalidation on body edit (#179/#188):
	//    (a) Syncing a tampered P-GOOD.md clears status=approved and approved_patch_* pins;
	//    (b) Passing the NEW tampered body's patch_sha directly against an approved DB row
	//        (SkipSync=true) reaches the approval-pin check and refuses with "prior approval"!
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-GOOD", Decision: "approve", ApplyWrite: false,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pGood.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "approved" {
		t.Fatalf("#179: expected approve without apply-write to succeed, got err=%v res=%+v", err, res)
	}
	goodMDPath := filepath.Join(storeDir, "proposals", "P-GOOD.md")
	rawGoodMD, _ := os.ReadFile(goodMDPath)
	tamperedPatch := "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,3 @@\n # Doc\n line 1\n+line 2 tampered\n"
	tamperedSHA := shaHex(tamperedPatch)
	// (b) Tamper payload_json in DB while status stays 'approved' and pass NEW body's patch_sha:
	rawDB179, err := sql.Open("sqlite", cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	var origPayloadJSON string
	if err := rawDB179.QueryRow(`SELECT payload_json FROM proposals WHERE proposal_id = 'P-GOOD'`).Scan(&origPayloadJSON); err != nil {
		t.Fatal(err)
	}
	tamperedPayloadJSON := strings.Replace(origPayloadJSON, "+line 2", "+line 2 tampered", 1)
	if _, err := rawDB179.Exec(`UPDATE proposals SET payload_json = ?, patch_sha = ? WHERE proposal_id = 'P-GOOD'`, tamperedPayloadJSON, tamperedSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-GOOD", Decision: "approve", ApplyWrite: true, SkipSync: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: tamperedSHA, Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrConflict) || !strings.Contains(err.Error(), "prior approval") {
		t.Fatalf("#179/#188: expected prior approval pin ErrConflict (not patch_sha mismatch) when passing new body's sha, got %v", err)
	}
	// Restore DB row back to approved original, then test (a) disk tamper demotion on sync.
	if _, err := rawDB179.Exec(`UPDATE proposals SET payload_json = ?, patch_sha = ? WHERE proposal_id = 'P-GOOD'`, origPayloadJSON, pGood.Proposal.PatchSHA); err != nil {
		t.Fatal(err)
	}
	_ = rawDB179.Close()
	tamperedMD := strings.Replace(string(rawGoodMD), "+line 2", "+line 2 tampered", 1)
	_ = os.WriteFile(goodMDPath, []byte(tamperedMD), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	catAfterTamper, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	for _, p := range catAfterTamper.Proposals {
		if p.ProposalID == "P-GOOD" && (p.Status != "pending" || p.ApprovedPatchRev != 0 || p.ApprovedPatchSHA != "") {
			t.Fatalf("#179/#188: disk tamper must clear approval status and pin, got %+v", p)
		}
	}
	// Restore original P-GOOD.md so we can test human apply -> already applied -> revert guards.
	_ = os.WriteFile(goodMDPath, rawGoodMD, 0o644)
	_ = p1

	// 6. Revert of non-applied proposal refused without --force
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-NO-BASE", Decision: "revert", Actor: "alice-op",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#179: expected ErrConflict reverting non-applied proposal, got %v", err)
	}

	// 7. Human applies P-GOOD -> re-approving already applied proposal fails with ErrConflict
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-GOOD", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pGood.Proposal.PatchSHA, Actor: "alice-op",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#179: human apply P-GOOD failed: err=%v res=%+v", err, res)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-GOOD", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pGood.Proposal.PatchSHA, Actor: "alice-op",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("#179: expected ErrConflict approving already-applied proposal, got %v", err)
	}

	// 8. Guardian CANNOT revert a human-applied proposal (ErrForbidden)!
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-GOOD", Decision: "revert", Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("#179: expected ErrForbidden when guardian attempts to revert human-applied proposal, got %v", err)
	}
}

func TestArchReReview_P2aAnd184_PrePopulatedSnapshotRebindAndPostApplyEdit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	origX := "# Doc\nsection1: a\nsection2: x\n"
	afterQ := "# Doc\nsection1: a-from-Q\nsection2: x\n"
	docPath := filepath.Join(wsDir, "docs", "doc.md")
	_ = os.WriteFile(docPath, []byte(afterQ), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.ProposalStore.Dir = storeDir
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	// Machine 1 creates rev 1, plants killed rev 1 mirror on disk.
	eng1, err := engine.Open(ctx, makeCfg("m1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close()

	p1, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-REBIND",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "tier1_doc",
			Scope:      "docs",
			TargetRef:  "ws:docs/doc.md",
			BaseSHA:    shaHex(origX),
			Summary:    "rev 1",
			Patch:      "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,3 +1,3 @@\n # Doc\n section1: a\n-section2: x\n+section2: y1\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rev1Mirror := `{"snapshot_id":"snap_killed_rev1","proposal_id":"P-REBIND","patch_rev":1,"patch_sha":"` + p1.Proposal.PatchSHA + `","root_id":"ws","rel_path":"docs/doc.md","existed":true,"pre_sha":"` + shaHex(origX) + `","post_sha":"` + shaHex("# Doc\nsection1: a\nsection2: y1\n") + `","pre_content_b64":"` + "IyBEb2MKc2VjdGlvbjE6IGEKc2VjdGlvbjI6IHgK" + `","created_at":"2026-11-01T00:00:00Z"}`
	_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-REBIND--rev1.json"), []byte(rev1Mirror), 0o644)

	// Reader 2 syncs while P-REBIND is STILL pending at rev 1 (Arch P2a setup).
	reader2Cfg := makeCfg("reader2.db")
	reader2, err := engine.Open(ctx, reader2Cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	// Verify pending proposal did NOT bind the leftover rev 1 mirror!
	catPending, _ := reader2.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	for _, p := range catPending.Proposals {
		if p.ProposalID == "P-REBIND" && p.SnapshotID != "" {
			t.Fatalf("Arch P2a: pending proposal must not bind leftover rev1 mirror, got snapshot_id=%q", p.SnapshotID)
		}
	}
	_ = reader2.Close()

	// Even simulate a pre-existing DB from an older binary that HAD bound snap_killed_rev1!
	rawR2, err := sql.Open("sqlite", reader2Cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawR2.Exec(`UPDATE proposals SET snapshot_id = 'snap_killed_rev1' WHERE proposal_id = 'P-REBIND'`); err != nil {
		t.Fatal(err)
	}
	_ = rawR2.Close()

	// Machine 1 supersedes P-REBIND to rev 2 and applies rev 2 against afterQ.
	p2, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-REBIND",
			BaseSHA:          shaHex(afterQ),
			Summary:          "rev 2",
			Patch:            "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,3 +1,3 @@\n # Doc\n section1: a-from-Q\n-section2: x\n+section2: y2\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REBIND", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: p2.Proposal.PatchRev, ExpectedPatchSHA: p2.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("apply rev 2: err=%v res=%+v", err, res)
	}

	// Reader 2 reopens with stale cached snap_killed_rev1 in its DB:
	// 1) Dry-run revert (without sync) MUST rebind to rev 2 (restore_sha == afterQ).
	// 2) Dry-run --force MUST also bind rev 2 (never snap_killed_rev1!).
	// 3) Sync + live revert MUST restore afterQ (preserving Q's edit!).
	reader2, err = engine.Open(ctx, reader2Cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reader2.Close()
	dryRev, err := reader2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REBIND", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dryRev.Meta["restore_sha"] != shaHex(afterQ) || dryRev.SnapshotID == "snap_killed_rev1" {
		t.Fatalf("Arch P2a: pre-populated reader dry-run must rebind rev 2 (restore_sha=%s), got err=%v res=%+v", shaHex(afterQ), err, dryRev)
	}
	dryForce, err := reader2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REBIND", Decision: "revert", DryRun: true, Force: true, Actor: "alice-op",
	})
	if err != nil || dryForce.Meta["restore_sha"] != shaHex(afterQ) || dryForce.SnapshotID == "snap_killed_rev1" {
		t.Fatalf("Arch P2a: --force dry-run must also bind rev 2, got err=%v res=%+v", err, dryForce)
	}
	// Remove rev 2 mirror temporarily: even --force MUST refuse instead of falling back to rev 1!
	rev2MirrorPath := filepath.Join(storeDir, "snapshots", "P-REBIND--rev2.json")
	rev2MirrorBytes, err := os.ReadFile(rev2MirrorPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(rev2MirrorPath)
	if _, err := reader2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REBIND", Decision: "revert", DryRun: true, Force: true, Actor: "alice-op",
	}); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("Arch P2a: when rev2 mirror is missing, --force must NOT fall back to rev1 snapshot, got err=%v", err)
	}
	// Restore rev 2 mirror and complete live revert via Reader 2.
	_ = os.WriteFile(rev2MirrorPath, rev2MirrorBytes, 0o644)
	if _, err := reader2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	liveRev, err := reader2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-REBIND", Decision: "revert", Actor: "guardian-agent",
	})
	if err != nil || liveRev.Status != "reverted" || liveRev.SnapshotID == "snap_killed_rev1" {
		t.Fatalf("Arch P2a: live revert must bind rev2 mirror, got err=%v res=%+v", err, liveRev)
	}
	if got, _ := os.ReadFile(docPath); string(got) != afterQ {
		t.Fatalf("Arch P2a: revert clobbered Q's edit! got %q, want %q", string(got), afterQ)
	}

	// #184: Machine 1 applies P-184, then an agent edits a typo inside P-184.md's diff body
	// (same rev 1, status still applied). Unsynced Machine 2 dry-run AND live revert MUST agree!
	doc184 := filepath.Join(wsDir, "docs", "typo.md")
	orig184 := "# Typo\nhello world\n"
	_ = os.WriteFile(doc184, []byte(orig184), 0o644)
	p184, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-184",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "tier1_doc",
			Scope:      "docs",
			TargetRef:  "ws:docs/typo.md",
			BaseSHA:    shaHex(orig184),
			Summary:    "fix greeting",
			Patch:      "--- a/docs/typo.md\n+++ b/docs/typo.md\n@@ -1,2 +1,2 @@\n # Typo\n-hello world\n+hello sidera\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-184", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: p184.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#184 apply: err=%v res=%+v", err, res)
	}
	// Edit P-184.md's diff body post-apply (changes patch_sha while status stays applied at rev 1).
	p184Path := filepath.Join(storeDir, "proposals", "P-184.md")
	raw184, _ := os.ReadFile(p184Path)
	edited184 := strings.Replace(string(raw184), "+hello sidera", "+hello sidera (note)", 1)
	_ = os.WriteFile(p184Path, []byte(edited184), 0o644)

	// Unsynced Machine 2 (has its own DB, has NOT run sync_proposals since P-184 was applied).
	m2, err := engine.Open(ctx, makeCfg("m2-184.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	dry184, err := m2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-184", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dry184.Status != "dry_run" || dry184.Meta["restore_sha"] != shaHex(orig184) {
		t.Fatalf("#184: unsynced machine 2 revert --dry-run must find exact-rev mirror and agree with live, got err=%v res=%+v", err, dry184)
	}
	live184, err := m2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-184", Decision: "revert", Actor: "guardian-agent",
	})
	if err != nil || live184.Status != "reverted" {
		t.Fatalf("#184: unsynced machine 2 live revert failed: err=%v res=%+v", err, live184)
	}
	if got, _ := os.ReadFile(doc184); string(got) != orig184 {
		t.Fatalf("#184: expected original content restored, got %q", string(got))
	}
}

func TestRound10_180_NoOverlayFrontmatterPatchApplyRevertAndSecondHost(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	origFM := "---\ntitle: Beacon Runbook\nstatus: archived\nauthority_weight: 1.5\naliases:\n  - legacy-beacon\n---\n# Beacon Runbook\nUnique_180_token runbook steps.\n"
	docPath := filepath.Join(wsDir, "docs", "beacon.md")
	_ = os.WriteFile(docPath, []byte(origFM), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, ".sidera-policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	makeCfg := func(dbSubdir string) config.Config {
		dbDir := filepath.Join(tmp, dbSubdir)
		_ = os.MkdirAll(dbDir, 0o755)
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(dbDir, "memory.db")
		cfg.ProposalStore.Dir = storeDir
		// Deliberately leave cfg.Curation.File empty (no curation block, default sibling curation.yaml absent).
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
		}}
		return cfg
	}

	m1Cfg := makeCfg("m1")
	m2Cfg := makeCfg("m2")
	eng1, err := engine.Open(ctx, m1Cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close()
	eng2, err := engine.Open(ctx, m2Cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	// Both machines index the initial archived frontmatter doc; neither creates curation.yaml.
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// Worker proposes removing status: archived, resetting authority_weight to 1.0, and removing aliases.
	patchUnarchive := strings.Join([]string{
		"--- a/docs/beacon.md",
		"+++ b/docs/beacon.md",
		"@@ -1,9 +1,6 @@",
		" ---",
		" title: Beacon Runbook",
		"-status: archived",
		"-authority_weight: 1.5",
		"-aliases:",
		"-  - legacy-beacon",
		"+authority_weight: 1.0",
		" ---",
		" # Beacon Runbook",
		" Unique_180_token runbook steps.",
		"",
	}, "\n")
	pResp, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-180-UNARCHIVE",
			Kind:       "file_patch",
			ChangeKind: "modify",
			RiskClass:  "doc_update",
			Scope:      "docs",
			TargetRef:  "ws:docs/beacon.md",
			BaseSHA:    shaHex(origFM),
			Summary:    "Unarchive beacon runbook and reset weight/aliases",
			Patch:      patchUnarchive,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-180-UNARCHIVE", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: pResp.Proposal.PatchRev, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#180 apply failed: err=%v res=%+v", err, res)
	}

	// Run guardian SOP steps on Machine 1: check_drift + bare presaturate.
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", IncludeUntracked: true, Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	// Verify NO spurious curation.yaml was created, row follows new file, and Recall returns it!
	if _, serr := os.Stat(filepath.Join(filepath.Dir(m1Cfg.Database.Path), "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("#180: bare discover on Machine 1 created spurious curation.yaml!")
	}
	checkRow := func(label string, eng *engine.CoreEngine, wantStatus string, wantWeight float64, wantAliases int) {
		t.Helper()
		cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		if err != nil {
			t.Fatalf("%s catalog: %v", label, err)
		}
		for _, tgt := range cat.Targets {
			if tgt.TargetKey == "ws:docs/beacon.md" {
				if tgt.CanonicalStatus != wantStatus || tgt.AuthorityWeight != wantWeight || len(tgt.Aliases) != wantAliases {
					t.Fatalf("#180 %s: got status=%q weight=%v aliases=%v, want status=%q weight=%v aliases=%d",
						label, tgt.CanonicalStatus, tgt.AuthorityWeight, tgt.Aliases, wantStatus, wantWeight, wantAliases)
				}
				return
			}
		}
		t.Fatalf("#180 %s: ws:docs/beacon.md not found", label)
	}
	checkRow("m1-after-apply", eng1, "active", 1.0, 0)
	rec1, err := eng1.Recall(ctx, memory.RecallRequest{Query: "Unique_180_token", Include: []string{"targets"}, SkipTelemetry: true})
	if err != nil || len(rec1.Targets) == 0 {
		t.Fatalf("#180: Machine 1 recall failed to return unarchived doc: err=%v targets=%+v", err, rec1.Targets)
	}

	// Machine 2 runs sync_proposals (#211 reconciles target immediately -> 0 drift) -> bare presaturate.
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	d2, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil || len(d2.Drift) != 0 {
		t.Fatalf("#180/#211: expected 0 drift on Machine 2 after sync_proposals, got err=%v drift=%+v", err, d2.Drift)
	}
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Stat(filepath.Join(filepath.Dir(m2Cfg.Database.Path), "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("#180: bare discover on Machine 2 created spurious curation.yaml!")
	}
	checkRow("m2-after-applied-elsewhere", eng2, "active", 1.0, 0)

	// Revert on Machine 1 -> row MUST immediately return to archived/1.5/1 alias with NO curation.yaml!
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-180-UNARCHIVE", Decision: "revert", Actor: "guardian-agent",
	}); err != nil || res.Status != "reverted" {
		t.Fatalf("#180 revert failed: err=%v res=%+v", err, res)
	}
	checkRow("m1-after-revert", eng1, "archived", 1.5, 1)
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Stat(filepath.Join(filepath.Dir(m1Cfg.Database.Path), "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("#180: bare discover after revert created spurious curation.yaml!")
	}
	checkRow("m1-after-revert-discover", eng1, "archived", 1.5, 1)
}

func TestRound10_181_NoOverlayRoleRulesAndAdoptedRootAuditReplay(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "other"), 0o755)

	// a.md: never curated, carries frontmatter aliases & weight.
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "a.md"), []byte("---\naliases:\n  - gateway\nauthority_weight: 1.4\n---\n# Doc A\nFrontmatter only.\n"), 0o644)
	// b.md: curated with aliases ONLY (no role curation), then overlay deleted.
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "b.md"), []byte("# Doc B\nAlias curated.\n"), 0o644)
	// c.md: plain uncurated doc.
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "c.md"), []byte("# Doc C\nPlain doc.\n"), 0o644)
	// d.md: curated with role=domain under an ad-hoc root ID that will be adopted into ws.
	_ = os.WriteFile(filepath.Join(wsDir, "other", "d.md"), []byte("# Doc D\nAdopted root role curation.\n"), 0o644)

	dbPath := filepath.Join(tmp, "memory.db")
	curPath := filepath.Join(tmp, "curation.yaml")

	// Start with ad-hoc root (no config roots) and curate d.md with role=domain so adoptRootID is exercised too!
	cfg0 := config.Default()
	cfg0.Database.Path = dbPath
	cfg0.Curation.File = curPath
	eng0, err := engine.Open(ctx, cfg0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng0.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootPaths: []string{wsDir}, Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	catRoots, _ := eng0.Catalog(ctx, memory.CatalogRequest{View: "roots"})
	if len(catRoots.ScanRoots) != 1 {
		t.Fatalf("expected 1 ad-hoc root, got %+v", catRoots.ScanRoots)
	}
	adhocID := catRoots.ScanRoots[0].RootID
	if _, err := eng0.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: adhocID, RelPath: "other/d.md", Role: "domain", Actor: "guardian-agent",
	}); err != nil {
		t.Fatal(err)
	}
	_ = eng0.Close()

	// Adopt adhocID -> ws in config, curate b.md with aliases ONLY (no role!).
	cfg1 := config.Default()
	cfg1.Database.Path = dbPath
	cfg1.Curation.File = curPath
	cfg1.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	eng1, err := engine.Open(ctx, cfg1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "docs/b.md", Aliases: []string{"curated-b"}, Actor: "guardian-agent",
	}); err != nil {
		t.Fatal(err)
	}
	_ = eng1.Close()

	// Delete curation.yaml, add role_rules: [{glob: "docs/**", role: domain}], reopen and discover!
	if err := os.Remove(curPath); err != nil {
		t.Fatal(err)
	}
	cfg2 := config.Default()
	cfg2.Database.Path = dbPath
	cfg2.Curation.File = curPath
	cfg2.ScanRoots = []config.RootConfig{{
		ID: "ws", Path: wsDir, AccessMode: "scan_only", DefaultRole: "knowledge",
		RoleRules: []config.RoleRuleConfig{{Glob: "docs/**", Role: "domain"}},
	}}
	eng2, err := engine.Open(ctx, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]memory.TargetSummary{}
	for _, tgt := range cat.Targets {
		byKey[tgt.TargetKey] = tgt
	}
	// All three docs/** files MUST pick up role: domain from role_rules!
	for _, k := range []string{"ws:docs/a.md", "ws:docs/b.md", "ws:docs/c.md"} {
		if byKey[k].Role != "domain" {
			t.Fatalf("#181: expected %s to take new role_rules role=domain, got %q", k, byKey[k].Role)
		}
	}
	// b.md MUST keep its curated alias; d.md MUST keep its pre-adoption curated role=domain!
	if len(byKey["ws:docs/b.md"].Aliases) != 1 || byKey["ws:docs/b.md"].Aliases[0] != "curated-b" {
		t.Fatalf("#181: expected b.md curated alias preserved, got %+v", byKey["ws:docs/b.md"].Aliases)
	}
	if byKey["ws:other/d.md"].Role != "domain" {
		t.Fatalf("#181/#169: expected adopted-root curated role=domain on other/d.md preserved, got %q", byKey["ws:other/d.md"].Role)
	}
	// Verify rebuilt curation.yaml does NOT mention a.md or c.md, and does NOT pin role on b.md!
	rawCur, err := os.ReadFile(curPath)
	if err != nil {
		t.Fatalf("#181: expected rebuilt curation.yaml for b.md & d.md: %v", err)
	}
	curText := string(rawCur)
	if strings.Contains(curText, "ws:docs/a.md") || strings.Contains(curText, "ws:docs/c.md") {
		t.Fatalf("#181: uncurated a.md/c.md must NOT be exported into curation.yaml:\n%s", curText)
	}
	if strings.Contains(curText, "role: knowledge") || strings.Contains(curText, "knowledge_kind: note") {
		t.Fatalf("#181: old config role/knowledge_kind must NOT be pinned into curation.yaml:\n%s", curText)
	}
}

func TestArchReReview_P2bAndP3a_CuratedTitleSummaryTagsAndAtomicHashRetry(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	origGuide := "# Orig Guide\nOriginal summary paragraph.\n"
	origPlain := "# Orig Plain\nPlain uncurated paragraph.\n"
	targetDoc := "# Target Doc\nReferenced destination.\n"
	guidePath := filepath.Join(wsDir, "docs", "guide.md")
	plainPath := filepath.Join(wsDir, "docs", "plain.md")
	_ = os.WriteFile(guidePath, []byte(origGuide), 0o644)
	_ = os.WriteFile(plainPath, []byte(origPlain), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "docs", "target.md"), []byte(targetDoc), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, ".sidera-policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

	makeCfg := func(dbName, curName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Curation.File = filepath.Join(tmp, curName)
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: ".sidera-policy.yaml",
		}}
		return cfg
	}

	engA, err := engine.Open(ctx, makeCfg("hostA.db", "curA.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer engA.Close()
	curBPath := filepath.Join(tmp, "curB.yaml")
	engB, err := engine.Open(ctx, makeCfg("hostB.db", "curB.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer engB.Close()

	if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// Arch P2b: Curate explicit title, summary, and tags on ws:docs/guide.md on Host B,
	// leave ws:docs/plain.md uncurated, then delete curB.yaml!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "ws", RelPath: "docs/guide.md", Actor: "guardian-agent",
		Title: "Curated Guide Title", Summary: "Curated Guide Summary", Tags: []string{"ops", "curated-tag"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(curBPath); err != nil {
		t.Fatal(err)
	}

	// Host A patches BOTH docs/guide.md (adding link to target.md + changing heading) and docs/plain.md.
	p1, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-P2B-GUIDE", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
			Scope: "docs", TargetRef: "ws:docs/guide.md", BaseSHA: shaHex(origGuide), Summary: "Update guide heading & link",
			Patch: "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -1,2 +1,2 @@\n-# Orig Guide\n-Original summary paragraph.\n+# Rewritten Heading\n+See [Target](target.md) for details.\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-P2B-GUIDE", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: p1.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("apply guide: err=%v res=%+v", err, res)
	}
	p2, err := engA.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-P2B-PLAIN", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
			Scope: "docs", TargetRef: "ws:docs/plain.md", BaseSHA: shaHex(origPlain), Summary: "Update plain heading",
			Patch: "--- a/docs/plain.md\n+++ b/docs/plain.md\n@@ -1,2 +1,2 @@\n-# Orig Plain\n-Plain uncurated paragraph.\n+# Fresh Plain Heading\n+Fresh plain summary.\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := engA.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-P2B-PLAIN", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: p2.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("apply plain: err=%v res=%+v", err, res)
	}

	// Arch P3a: Block BOTH knowledge_links insert AND any compensating content_hash update BEFORE sync_proposals!
	// Because content_hash is NOT advanced in tx 1 (it advances atomically inside tx 2),
	// failure leaves content_hash at origGuide even when compensating writes are blocked!
	hostBDB, err := sql.Open("sqlite", filepath.Join(tmp, "hostB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer hostBDB.Close()
	if _, err := hostBDB.Exec(`
		CREATE TRIGGER fail_links_p3a BEFORE INSERT ON knowledge_links
		BEGIN SELECT RAISE(ABORT, 'simulated link failure'); END;
		CREATE TRIGGER fail_comp_hash_p3a BEFORE UPDATE OF content_hash ON knowledge_targets
		WHEN NEW.target_key = 'ws:docs/guide.md' AND OLD.content_hash != NEW.content_hash AND NEW.content_hash = '` + shaHex(origGuide) + `'
		BEGIN SELECT RAISE(ABORT, 'simulated compensating write failure'); END;
	`); err != nil {
		t.Fatal(err)
	}

	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	dFail, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	sawGuideMod := false
	for _, item := range dFail.Drift {
		if item.RelPath == "docs/guide.md" && item.Kind == "modified" {
			sawGuideMod = true
		}
	}
	if !sawGuideMod {
		t.Fatalf("Arch P3a: expected docs/guide.md to report modified on tx 2 failure, got %+v", dFail.Drift)
	}
	var hashStillOld string
	_ = hostBDB.QueryRow(`SELECT content_hash FROM knowledge_targets WHERE target_key = 'ws:docs/guide.md'`).Scan(&hashStillOld)
	if hashStillOld != shaHex(origGuide) {
		t.Fatalf("Arch P3a: content_hash must remain unadvanced on tx 2 failure without compensating write (got %s, want %s)", hashStillOld, shaHex(origGuide))
	}

	// Drop failure triggers -> next check_drift retries atomically and restores inlink_count = 1!
	if _, err := hostBDB.Exec(`DROP TRIGGER fail_links_p3a; DROP TRIGGER fail_comp_hash_p3a;`); err != nil {
		t.Fatal(err)
	}
	dRetry, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	sawApplied := false
	for _, item := range dRetry.Drift {
		if item.RelPath == "docs/guide.md" && item.Kind == "applied_elsewhere" {
			sawApplied = true
		}
	}
	if !sawApplied {
		t.Fatalf("Arch P3a: expected applied_elsewhere on retry, got %+v", dRetry.Drift)
	}
	var inlinks int
	_ = hostBDB.QueryRow(`SELECT inlink_count FROM knowledge_targets WHERE target_key = 'ws:docs/target.md'`).Scan(&inlinks)
	if inlinks != 1 {
		t.Fatalf("Arch P3a: expected target.md inlink_count=1 after retry, got %d", inlinks)
	}

	// Arch P2b: Verify SQLite row kept curated title/summary/tags on guide.md while plain.md picked up new heading!
	checkTargets := func(stage string) {
		t.Helper()
		cat, err := engB.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		if err != nil {
			t.Fatal(err)
		}
		byKey := map[string]memory.TargetSummary{}
		for _, tgt := range cat.Targets {
			byKey[tgt.TargetKey] = tgt
		}
		g := byKey["ws:docs/guide.md"]
		if g.Title != "Curated Guide Title" || g.Summary != "Curated Guide Summary" || len(g.Tags) != 2 {
			t.Fatalf("Arch P2b (%s): curated title/summary/tags lost on guide.md: got %+v", stage, g)
		}
		p := byKey["ws:docs/plain.md"]
		if p.Title != "Fresh Plain Heading" || p.Summary != "Fresh plain summary." {
			t.Fatalf("Arch P2b (%s): uncurated plain.md failed to pick up new file heading/summary: got %+v", stage, p)
		}
	}
	checkTargets("after-applied-elsewhere")

	// Now run bare presaturate on Host B with curB.yaml STILL missing -> rebuilt curB.yaml MUST contain
	// guide.md's curated title, summary, and tags, and MUST NOT contain plain.md!
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	checkTargets("after-overlay-rebuild")
	rebuiltBytes, err := os.ReadFile(curBPath)
	if err != nil {
		t.Fatalf("Arch P2b: expected rebuilt curB.yaml to exist: %v", err)
	}
	rebuilt := string(rebuiltBytes)
	if !strings.Contains(rebuilt, "Curated Guide Title") || !strings.Contains(rebuilt, "Curated Guide Summary") || !strings.Contains(rebuilt, "curated-tag") {
		t.Fatalf("Arch P2b: rebuilt curB.yaml omitted curated title/summary/tags:\n%s", rebuilt)
	}
	if strings.Contains(rebuilt, "ws:docs/plain.md") {
		t.Fatalf("Arch P2b: uncurated plain.md must not appear in rebuilt curB.yaml:\n%s", rebuilt)
	}
}

func TestRound10_185_DisabledRootProposalsMarkedAwaitingHuman(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	roDir := filepath.Join(tmp, "ro")
	_ = os.MkdirAll(filepath.Join(roDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(roDir, "docs", "note.md"), []byte("# Note\nv1\n"), 0o644)

	dbPath := filepath.Join(tmp, "memory.db")
	cfg1 := config.Default()
	cfg1.Database.Path = dbPath
	cfg1.Governance.HumanActors = []string{"alice-op"}
	cfg1.WriteRoots = []config.RootConfig{{
		ID: "ro", Path: roDir, AccessMode: "read_write", PromotionPolicy: "human_review",
	}}
	eng1, err := engine.Open(ctx, cfg1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-185", Kind: "file_patch", ChangeKind: "modify",
			Scope: "docs", TargetRef: "ro:docs/note.md", BaseSHA: shaHex("# Note\nv1\n"),
			Summary: "edit before disable",
			Patch:   "--- a/docs/note.md\n+++ b/docs/note.md\n@@ -1,2 +1,2 @@\n # Note\n-v1\n+v2\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = eng1.Close()

	// Now disable the root as a leftover read_only root (e.g. removed from memory.yaml).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE knowledge_roots SET promotion_policy = 'read_only', status = 'disabled' WHERE root_id = 'ro'`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	cfg2 := config.Default()
	cfg2.Database.Path = dbPath
	cfg2.Governance.HumanActors = []string{"alice-op"}
	eng2, err := engine.Open(ctx, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	diag, err := eng2.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.PendingProposals) != 1 || !diag.PendingProposals[0].AwaitingHuman || !strings.Contains(diag.PendingProposals[0].AwaitingHumanReason, "disabled") {
		t.Fatalf("#185: proposal on disabled root must have awaiting_human=true with disabled reason, got %+v", diag.PendingProposals)
	}

	// #188: Verify reflect propose --target-path without explicit root names ambiguity
	// when multiple writable roots exist vs no writable roots when none exist.
	if _, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "docs", TargetPath: "docs/a.md", Summary: "no root",
			Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1 +1 @@\n-a\n+b\n",
		},
	}); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "no active writable root") {
		t.Fatalf("#188: expected explicit no-writable-root error, got %v", err)
	}
	w1, w2 := filepath.Join(tmp, "w1"), filepath.Join(tmp, "w2")
	_ = os.MkdirAll(w1, 0o755)
	_ = os.MkdirAll(w2, 0o755)
	cfgAmbig := config.Default()
	cfgAmbig.Database.Path = filepath.Join(tmp, "ambig.db")
	cfgAmbig.WriteRoots = []config.RootConfig{
		{ID: "alpha", Path: w1, AccessMode: "read_write", PromotionPolicy: "human_review"},
		{ID: "beta", Path: w2, AccessMode: "read_write", PromotionPolicy: "human_review"},
	}
	engAmbig, err := engine.Open(ctx, cfgAmbig)
	if err != nil {
		t.Fatal(err)
	}
	defer engAmbig.Close()
	if _, err := engAmbig.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			Kind: "file_patch", ChangeKind: "modify", Scope: "docs", TargetPath: "docs/a.md", Summary: "ambig root",
			Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1 +1 @@\n-a\n+b\n",
		},
	}); !errors.Is(err, memory.ErrInvalidInput) || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("#188: expected ambiguous writable roots error naming alpha & beta, got %v", err)
	}
}

func TestRound11_ArchP1And192_SnapshotIntegrityAndPostApplyEdits(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(storeDir, 0o755)

	origA := "# Doc A\noriginal-a\n"
	origB := "# Doc B\noriginal-b\n"
	origC := "# Doc C\noriginal-c\n"
	docA := filepath.Join(wsDir, "docs", "a.md")
	docB := filepath.Join(wsDir, "docs", "b.md")
	docC := filepath.Join(wsDir, "docs", "c.md")
	_ = os.WriteFile(docA, []byte(origA), 0o644)
	_ = os.WriteFile(docB, []byte(origB), 0o644)
	_ = os.WriteFile(docC, []byte(origC), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

	makeCfg := func(dbName string) config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, dbName)
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		return cfg
	}

	eng1, err := engine.Open(ctx, makeCfg("m1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close()

	// --- Arch P1: Corrupt mirror payload (valid base64, wrong bytes) ---
	pA, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-CORRUPT", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
			Scope: "docs", TargetRef: "ws:docs/a.md", BaseSHA: shaHex(origA), Summary: "edit a",
			Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Doc A\n-original-a\n+updated-a\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-CORRUPT", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pA.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("apply P-CORRUPT: err=%v res=%+v", err, res)
	}
	// Corrupt pre_content_b64 in P-CORRUPT--rev1.json (valid base64 of "CORRUPTED!", does not match pre_sha).
	mirrorAPath := filepath.Join(storeDir, "snapshots", "P-CORRUPT--rev1.json")
	rawMirrorA, err := os.ReadFile(mirrorAPath)
	if err != nil {
		t.Fatal(err)
	}
	// Replace pre_content_b64 value with valid base64 of wrong bytes ("Q09SUlVQVEVEIQ==" = "CORRUPTED!").
	var mMap map[string]any
	if err := json.Unmarshal(rawMirrorA, &mMap); err != nil {
		t.Fatal(err)
	}
	mMap["pre_content_b64"] = "Q09SUlVQVEVEIQ=="
	damagedMirrorA, _ := json.Marshal(mMap)
	if err := os.WriteFile(mirrorAPath, damagedMirrorA, 0o644); err != nil {
		t.Fatal(err)
	}

	// (a) On fresh DB2 (no intact SQLite snapshot), sync MUST warn & skip corrupt mirror,
	//     and BOTH dry-run AND live revert MUST return ErrConflict without touching docs/a.md!
	engFresh, err := engine.Open(ctx, makeCfg("fresh-corrupt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer engFresh.Close()
	syncRep, err := engFresh.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	warns, _ := syncRep.Meta["warnings"].([]string)
	sawCorruptWarn := false
	for _, w := range warns {
		if strings.Contains(w, "corrupt snapshot mirror") {
			sawCorruptWarn = true
		}
	}
	if !sawCorruptWarn {
		t.Fatalf("Arch P1: expected sync_proposals warning for corrupt mirror, got %+v", syncRep.Meta)
	}
	if _, err := engFresh.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-CORRUPT", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("Arch P1: dry-run revert with only corrupt mirror must fail with ErrConflict, got %v", err)
	}
	if _, err := engFresh.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-CORRUPT", Decision: "revert", Actor: "guardian-agent",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("Arch P1: live revert with only corrupt mirror must fail with ErrConflict, got %v", err)
	}
	if got, _ := os.ReadFile(docA); string(got) != "# Doc A\nupdated-a\n" {
		t.Fatalf("Arch P1: target file was modified despite corrupt mirror! got %q", string(got))
	}

	// (b) On Machine 1 (which HAS an intact SQLite snapshot row for rev 1), BOTH dry-run
	//     and live revert MUST skip the damaged mirror, verify the SQLite snapshot, and restore origA!
	dryM1, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-CORRUPT", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	})
	if err != nil || dryM1.Meta["restore_sha"] != shaHex(origA) {
		t.Fatalf("Arch P1: dry-run on M1 should fall back to intact SQLite snapshot, got err=%v res=%+v", err, dryM1)
	}
	liveM1, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-CORRUPT", Decision: "revert", Actor: "guardian-agent",
	})
	if err != nil || liveM1.Status != "reverted" {
		t.Fatalf("Arch P1: live revert on M1 should fall back to intact SQLite snapshot, got err=%v res=%+v", err, liveM1)
	}
	if got, _ := os.ReadFile(docA); string(got) != origA {
		t.Fatalf("Arch P1: expected exact origA restored, got %q", string(got))
	}

	// --- #192 (a): Applied proposal whose .md has patch_rev edited 1 -> 2 post-apply ---
	pB, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-192-REV", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
			Scope: "docs", TargetRef: "ws:docs/b.md", BaseSHA: shaHex(origB), Summary: "edit b",
			Patch: "--- a/docs/b.md\n+++ b/docs/b.md\n@@ -1,2 +1,2 @@\n # Doc B\n-original-b\n+updated-b\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-192-REV", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pB.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#192 apply P-192-REV: err=%v res=%+v", err, res)
	}
	pBPath := filepath.Join(storeDir, "proposals", "P-192-REV.md")
	rawPB, _ := os.ReadFile(pBPath)
	_ = os.WriteFile(pBPath, []byte(strings.Replace(string(rawPB), "patch_rev: 1", "patch_rev: 2", 1)), 0o644)
	// Sync on M1 so DB advances to patch_rev 2, then test BOTH while edited AND after putting .md back!
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if dryB, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-192-REV", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	}); err != nil || dryB.Meta["restore_sha"] != shaHex(origB) {
		t.Fatalf("#192: dry-run revert with edited patch_rev=2 must recover via post_sha match, got err=%v res=%+v", err, dryB)
	}
	// Put .md back to patch_rev: 1 (sync still keeps DB rev=2) and run live revert!
	_ = os.WriteFile(pBPath, rawPB, 0o644)
	if liveB, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-192-REV", Decision: "revert", Actor: "guardian-agent",
	}); err != nil || liveB.Status != "reverted" {
		t.Fatalf("#192: live revert after restoring .md patch_rev=1 must succeed, got err=%v res=%+v", err, liveB)
	}
	if got, _ := os.ReadFile(docB); string(got) != origB {
		t.Fatalf("#192: expected origB restored, got %q", string(got))
	}

	// --- #192 (b): Applied proposal whose .md destination is edited post-apply (fresh DB) ---
	pC, err := eng1.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose", Actor: "worker-1",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-192-DEST", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
			Scope: "docs", TargetRef: "ws:docs/c.md", BaseSHA: shaHex(origC), Summary: "edit c",
			Patch: "--- a/docs/c.md\n+++ b/docs/c.md\n@@ -1,2 +1,2 @@\n # Doc C\n-original-c\n+updated-c\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-192-DEST", Decision: "approve", ApplyWrite: true,
		ExpectedPatchRev: 1, ExpectedPatchSHA: pC.Proposal.PatchSHA, Actor: "guardian-agent",
	}); err != nil || res.Status != "applied" {
		t.Fatalf("#192 apply P-192-DEST: err=%v res=%+v", err, res)
	}
	pCPath := filepath.Join(storeDir, "proposals", "P-192-DEST.md")
	rawPC, _ := os.ReadFile(pCPath)
	editedPC := strings.Replace(string(rawPC), "target_ref: ws:docs/c.md", "target_ref: ws:docs/a.md", 1)
	editedPC = strings.Replace(editedPC, "target_path: docs/c.md", "target_path: docs/a.md", 1)
	_ = os.WriteFile(pCPath, []byte(editedPC), 0o644)

	// Fresh DB2 syncs P-192-DEST AFTER the destination edit; dry-run & live revert MUST still restore docs/c.md!
	eng2, err := engine.Open(ctx, makeCfg("m2-192-dest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	if dryC, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-192-DEST", Decision: "revert", DryRun: true, Actor: "guardian-agent",
	}); err != nil || dryC.Meta["restore_sha"] != shaHex(origC) {
		t.Fatalf("#192: fresh DB dry-run revert with edited destination must recover via post_sha match, got err=%v res=%+v", err, dryC)
	}
	// Restore original .md and run live revert on fresh DB2 too.
	_ = os.WriteFile(pCPath, rawPC, 0o644)
	if liveC, err := eng2.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-192-DEST", Decision: "revert", Actor: "guardian-agent",
	}); err != nil || liveC.Status != "reverted" {
		t.Fatalf("#192: fresh DB live revert must restore docs/c.md, got err=%v res=%+v", err, liveC)
	}
	if got, _ := os.ReadFile(docC); string(got) != origC {
		t.Fatalf("#192: expected origC restored, got %q", string(got))
	}
}

func TestRound11_190_194_195_TwoAppliesBehindAdoptedScopeAndFeedbackClear(t *testing.T) {
	ctx := context.Background()

	// --- #190 & Arch P2b: Two applies behind (two hosts) + hand-edit before apply (one host) ---
	t.Run("190_two_applies_behind_and_hand_edit_before_apply", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		v0 := "---\ntitle: Runbook V0\ndescription: Old summary v0\nstatus: archived\nauthority_weight: 1.5\naliases:\n  - old-alias\n---\n# Runbook V0\nbody line 1\n"
		docPath := filepath.Join(wsDir, "docs", "runbook.md")
		_ = os.WriteFile(docPath, []byte(v0), 0o644)
		handDocPath := filepath.Join(wsDir, "docs", "hand.md")
		handV0 := "---\ndescription: Hand old desc\nauthority_weight: 1.4\n---\n# Hand\nline 1\n"
		_ = os.WriteFile(handDocPath, []byte(handV0), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

		makeCfg := func(sub string) config.Config {
			d := filepath.Join(tmp, sub)
			_ = os.MkdirAll(d, 0o755)
			cfg := config.Default()
			cfg.Database.Path = filepath.Join(d, "memory.db")
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			cfg.WriteRoots = []config.RootConfig{{
				ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
				PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			}}
			return cfg
		}

		cfg1, cfg2 := makeCfg("h1"), makeCfg("h2")
		eng1, err := engine.Open(ctx, cfg1)
		if err != nil {
			t.Fatal(err)
		}
		defer eng1.Close()
		eng2, err := engine.Open(ctx, cfg2)
		if err != nil {
			t.Fatal(err)
		}
		defer eng2.Close()

		if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}

		// Repro A: Host 1 applies P1 (changes description, unarchives, resets weight & aliases),
		// then applies P2 (body-only change) BEFORE Host 2 syncs!
		p1, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-190-1", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
				Scope: "docs", TargetRef: "ws:docs/runbook.md", BaseSHA: shaHex(v0), Summary: "update frontmatter",
				Patch: "--- a/docs/runbook.md\n+++ b/docs/runbook.md\n@@ -1,10 +1,6 @@\n ---\n title: Runbook V0\n-description: Old summary v0\n-status: archived\n-authority_weight: 1.5\n-aliases:\n-  - old-alias\n+description: Fresh summary v1\n ---\n # Runbook V0\n body line 1\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-190-1", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p1.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#190 apply P1: err=%v res=%+v", err, res)
		}
		v1Bytes, _ := os.ReadFile(docPath)
		p2, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-190-2", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
				Scope: "docs", TargetRef: "ws:docs/runbook.md", BaseSHA: shaHex(string(v1Bytes)), Summary: "update body",
				Patch: "--- a/docs/runbook.md\n+++ b/docs/runbook.md\n@@ -3,4 +3,4 @@\n description: Fresh summary v1\n ---\n # Runbook V0\n-body line 1\n+body line 2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-190-2", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p2.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#190 apply P2: err=%v res=%+v", err, res)
		}

		// Host 2 (still at v0 — two applies behind!) runs sync_proposals -> check_drift -> bare discover.
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", IncludeUntracked: true, Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, serr := os.Stat(filepath.Join(filepath.Dir(cfg2.Database.Path), "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("#190 Repro A: two-applies-behind host created spurious curation.yaml!")
		}
		cat2, _ := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		for _, tgt := range cat2.Targets {
			if tgt.TargetKey == "ws:docs/runbook.md" {
				if tgt.Summary != "Fresh summary v1" || tgt.CanonicalStatus != "active" || tgt.AuthorityWeight != 1.0 || len(tgt.Aliases) != 0 {
					t.Fatalf("#190 Repro A: stale v0 frontmatter pinned on Host 2! got %+v", tgt)
				}
			}
		}

		// Repro B (one host): hand-edit frontmatter on hand.md, then apply a body patch BEFORE any discover!
		handEdited := "---\ndescription: Hand new desc\nauthority_weight: 1.0\n---\n# Hand\nline 1\n"
		_ = os.WriteFile(handDocPath, []byte(handEdited), 0o644)
		pHand, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-190-HAND", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
				Scope: "docs", TargetRef: "ws:docs/hand.md", BaseSHA: shaHex(handEdited), Summary: "body edit after hand frontmatter edit",
				Patch: "--- a/docs/hand.md\n+++ b/docs/hand.md\n@@ -4,3 +4,3 @@\n ---\n # Hand\n-line 1\n+line 2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-190-HAND", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pHand.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#190 Repro B apply: err=%v res=%+v", err, res)
		}
		if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, serr := os.Stat(filepath.Join(filepath.Dir(cfg1.Database.Path), "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("#190 Repro B: hand-edit before apply created spurious curation.yaml!")
		}
		cat1, _ := eng1.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		for _, tgt := range cat1.Targets {
			if tgt.TargetKey == "ws:docs/hand.md" {
				if tgt.Summary != "Hand new desc" || tgt.AuthorityWeight != 1.0 {
					t.Fatalf("#190 Repro B: old frontmatter pinned after hand-edit + body apply! got %+v", tgt)
				}
			}
		}
	})

	// --- #194: Adopting an ad-hoc root rewrites derived scopes without creating curation.yaml ---
	t.Run("194_adopt_root_rewrites_derived_scopes", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "one.md"), []byte("# One\nAlpha doc.\n"), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "top.md"), []byte("# Top\nTop level doc.\n"), 0o644)

		dbDir := filepath.Join(tmp, "db")
		_ = os.MkdirAll(dbDir, 0o755)
		dbPath := filepath.Join(dbDir, "memory.db")

		cfg0 := config.Default()
		cfg0.Database.Path = dbPath
		eng0, err := engine.Open(ctx, cfg0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng0.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", RootPaths: []string{wsDir}, Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		_ = eng0.Close()

		// Adopt ad-hoc root as id="notes" with no overlay file!
		cfg1 := config.Default()
		cfg1.Database.Path = dbPath
		cfg1.ScanRoots = []config.RootConfig{{ID: "notes", Path: wsDir, AccessMode: "scan_only"}}
		eng1, err := engine.Open(ctx, cfg1)
		if err != nil {
			t.Fatal(err)
		}
		defer eng1.Close()

		pres, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
		if err != nil {
			t.Fatal(err)
		}
		if _, serr := os.Stat(filepath.Join(dbDir, "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("#194: adopted root created spurious curation.yaml! meta=%+v", pres.Meta)
		}
		cat, _ := eng1.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		for _, tgt := range cat.Targets {
			if tgt.TargetKey == "notes:docs/one.md" && tgt.Scope != "root:notes:docs" {
				t.Fatalf("#194: expected derived scope root:notes:docs, got %q", tgt.Scope)
			}
			if tgt.TargetKey == "notes:top.md" && tgt.Scope != "root:notes" {
				t.Fatalf("#194: expected derived scope root:notes, got %q", tgt.Scope)
			}
		}
		rec, err := eng1.Recall(ctx, memory.RecallRequest{Query: "Alpha doc", Scope: "root:notes:docs", Include: []string{"targets"}, SkipTelemetry: true})
		if err != nil || len(rec.Targets) != 1 || rec.Targets[0].TargetKey != "notes:docs/one.md" {
			t.Fatalf("#194: scope-filtered recall on adopted root missed target: err=%v targets=%+v", err, rec.Targets)
		}
	})

	// --- #195 & Arch P3: Guardian apply & remote drift refresh clear misleading feedback atomically ---
	t.Run("195_apply_and_drift_clear_misleading_feedback_atomically", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		orig := "# Flaky Doc\nWrong port 1234.\n"
		docPath := filepath.Join(wsDir, "docs", "flaky.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "ref.md"), []byte("# Ref\nLinked target.\n"), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

		makeCfg := func(dbName string) config.Config {
			cfg := config.Default()
			cfg.Database.Path = filepath.Join(tmp, dbName)
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			cfg.WriteRoots = []config.RootConfig{{
				ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			}}
			return cfg
		}

		engA, err := engine.Open(ctx, makeCfg("a.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer engA.Close()
		engB, err := engine.Open(ctx, makeCfg("b.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer engB.Close()

		if _, err := engA.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}

		// Worker marks ws:docs/flaky.md misleading on BOTH hosts!
		for _, e := range []*engine.CoreEngine{engA, engB} {
			if _, err := e.Reflect(ctx, memory.ReflectRequest{
				Mode: "feedback", Actor: "worker-1",
				Feedback: &memory.TargetFeedbackInput{TargetKey: "ws:docs/flaky.md", Signal: "misleading", Note: "port changed"},
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Host A applies fix (also linking ref.md so tx 2 inserts into knowledge_links).
		pResp, err := engA.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-195", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
				Scope: "docs", TargetRef: "ws:docs/flaky.md", BaseSHA: shaHex(orig), Summary: "fix port",
				Patch: "--- a/docs/flaky.md\n+++ b/docs/flaky.md\n@@ -1,2 +1,2 @@\n # Flaky Doc\n-Wrong port 1234.\n+Right port 5678 (see [Ref](ref.md)).\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := engA.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-195", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#195 apply: err=%v res=%+v", err, res)
		}

		// Verify Host A immediately cleared negative_count, cleared_at, and diagnose search_telemetry!
		checkFeedbackCleared := func(label, dbFile string, eng *engine.CoreEngine, wantNeg, wantOpen int) {
			t.Helper()
			raw, err := sql.Open("sqlite", dbFile)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			var neg, openCnt int
			_ = raw.QueryRow(`SELECT negative_count FROM target_stats WHERE target_key = 'ws:docs/flaky.md'`).Scan(&neg)
			_ = raw.QueryRow(`SELECT COUNT(*) FROM target_feedback_events WHERE target_key = 'ws:docs/flaky.md' AND signal = 'misleading' AND cleared_at = ''`).Scan(&openCnt)
			if neg != wantNeg || openCnt != wantOpen {
				t.Fatalf("#195 (%s): got negative_count=%d open_events=%d, want neg=%d open=%d", label, neg, openCnt, wantNeg, wantOpen)
			}
			if wantNeg == 0 {
				diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
				if err != nil {
					t.Fatal(err)
				}
				if diag.SearchTelemetry != nil && len(diag.SearchTelemetry.LowAdoptionTargets) > 0 {
					t.Fatalf("#195 (%s): expected cleared doc removed from LowAdoptionTargets, got %+v", label, diag.SearchTelemetry.LowAdoptionTargets)
				}
			}
		}
		checkFeedbackCleared("hostA-after-apply", filepath.Join(tmp, "a.db"), engA, 0, 0)

		// Host B: inject tx 2 failure BEFORE sync_proposals -> feedback MUST stay intact (not prematurely cleared)!
		rawB, err := sql.Open("sqlite", filepath.Join(tmp, "b.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer rawB.Close()
		if _, err := rawB.Exec(`CREATE TRIGGER fail_links_195 BEFORE INSERT ON knowledge_links BEGIN SELECT RAISE(ABORT, 'tx2 fail'); END;`); err != nil {
			t.Fatal(err)
		}
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		checkFeedbackCleared("hostB-after-failed-tx2", filepath.Join(tmp, "b.db"), engB, 1, 1)

		// Drop trigger -> retry check_drift -> advances hash AND clears misleading feedback atomically!
		if _, err := rawB.Exec(`DROP TRIGGER fail_links_195;`); err != nil {
			t.Fatal(err)
		}
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "ws", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		checkFeedbackCleared("hostB-after-retry-drift", filepath.Join(tmp, "b.db"), engB, 0, 0)
	})
}

func TestRound11_196_MutationNeighborCases(t *testing.T) {
	ctx := context.Background()

	// 1. #196/#180: reconcileAppliedFromMirror passes pre-write bytes with no overlay ->
	//    frontmatter changes follow new file and create NO spurious curation.yaml!
	t.Run("reconcile_from_mirror_passes_pre_bytes", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		dbDir := filepath.Join(tmp, "db")
		for _, d := range []string{filepath.Join(wsDir, "docs"), filepath.Join(storeDir, "snapshots"), dbDir} {
			_ = os.MkdirAll(d, 0o755)
		}
		orig := "---\nstatus: archived\nauthority_weight: 1.5\n---\n# Doc\nv1\n"
		after := "---\nauthority_weight: 1.0\n---\n# Doc\nv1\n"
		docPath := filepath.Join(wsDir, "docs", "rec.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

		cfg := config.Default()
		cfg.Database.Path = filepath.Join(dbDir, "memory.db")
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}

		p, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-REC-196", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
				Scope: "docs", TargetRef: "ws:docs/rec.md", BaseSHA: shaHex(orig), Summary: "unarchive via reconcile",
				Patch: "--- a/docs/rec.md\n+++ b/docs/rec.md\n@@ -1,6 +1,5 @@\n ---\n-status: archived\n-authority_weight: 1.5\n+authority_weight: 1.0\n ---\n # Doc\n v1\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate crash right after disk write + mirror write (before DB commit):
		_ = os.WriteFile(docPath, []byte(after), 0o644)
		mirrorPayload, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_rec_196",
			"proposal_id":     "P-REC-196",
			"patch_rev":       1,
			"patch_sha":       p.Proposal.PatchSHA,
			"root_id":         "ws",
			"rel_path":        "docs/rec.md",
			"existed":         true,
			"pre_sha":         shaHex(orig),
			"post_sha":        shaHex(after),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(orig)),
			"created_at":      "2026-12-01T00:00:00Z",
		})
		_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-REC-196--rev1.json"), mirrorPayload, 0o644)

		// Re-running Resolve triggers reconcileAppliedFromMirror -> MUST update target to active/1.0 and create NO curation.yaml!
		if res, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-REC-196", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#196 reconcile apply: err=%v res=%+v", err, res)
		}
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, serr := os.Stat(filepath.Join(dbDir, "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("#196: reconcileAppliedFromMirror triggered spurious curation.yaml!")
		}
		cat, _ := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		for _, tgt := range cat.Targets {
			if tgt.TargetKey == "ws:docs/rec.md" && (tgt.CanonicalStatus != "active" || tgt.AuthorityWeight != 1.0) {
				t.Fatalf("#196: expected active/1.0 after mirror reconcile, got %+v", tgt)
			}
		}
	})

	// 2. #196/#181: role_rules change in memory.yaml followed directly by an apply (no overlay) ->
	//    doc takes the new role_rules role on apply instead of pinning the old role!
	t.Run("role_rules_change_followed_by_apply_without_overlay", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		dbDir := filepath.Join(tmp, "db")
		for _, d := range []string{filepath.Join(wsDir, "docs"), dbDir} {
			_ = os.MkdirAll(d, 0o755)
		}
		orig := "---\naliases:\n  - gw\n---\n# Guide\nv1\n"
		docPath := filepath.Join(wsDir, "docs", "guide.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  doc_update:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: doc_update
`), 0o644)

		dbPath := filepath.Join(dbDir, "memory.db")
		cfg1 := config.Default()
		cfg1.Database.Path = dbPath
		cfg1.Governance.HumanActors = []string{"alice-op"}
		cfg1.Lifecycle.GuardianLiveApply = true
		cfg1.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng1, err := engine.Open(ctx, cfg1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		p, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-RR-196", Kind: "file_patch", ChangeKind: "modify", RiskClass: "doc_update",
				Scope: "docs", TargetRef: "ws:docs/guide.md", BaseSHA: shaHex(orig), Summary: "bump v2",
				Patch: "--- a/docs/guide.md\n+++ b/docs/guide.md\n@@ -4,3 +4,3 @@\n ---\n # Guide\n-v1\n+v2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = eng1.Close()

		// Reopen with role_rules adding docs/** -> domain, then apply immediately WITHOUT running discover first!
		cfg2 := cfg1
		cfg2.WriteRoots[0].RoleRules = []config.RoleRuleConfig{{Glob: "docs/**", Role: "domain"}}
		eng2, err := engine.Open(ctx, cfg2)
		if err != nil {
			t.Fatal(err)
		}
		defer eng2.Close()
		if res, err := eng2.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-RR-196", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#196 apply after role_rules change: err=%v res=%+v", err, res)
		}
		// #200: Assert role=domain IMMEDIATELY after Resolve (before Discover presaturate),
		// directly guarding the (isLegacy || ae.Role != "") gate in reindexSingleTargetWithPre!
		catImmediate, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		if err != nil {
			t.Fatal(err)
		}
		foundImmediate := false
		for _, tgt := range catImmediate.Targets {
			if tgt.TargetKey == "ws:docs/guide.md" {
				foundImmediate = true
				if tgt.Role != "domain" {
					t.Fatalf("#200/#181: expected role=domain IMMEDIATELY after apply following role_rules change (without pinning stale role=knowledge), got %q", tgt.Role)
				}
			}
		}
		if !foundImmediate {
			t.Fatalf("#200/#181: ws:docs/guide.md missing from catalog immediately after apply")
		}
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, serr := os.Stat(filepath.Join(dbDir, "curation.yaml")); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("#196: role_rules change + apply created spurious curation.yaml!")
		}
		cat, _ := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
		for _, tgt := range cat.Targets {
			if tgt.TargetKey == "ws:docs/guide.md" && tgt.Role != "domain" {
				t.Fatalf("#196: expected role=domain after role_rules change + apply + discover, got %q", tgt.Role)
			}
		}
	})
}

func TestRound12_ArchP1And199_DurableAppliedProofAndCorruptMirrorMessage(t *testing.T) {
	ctx := context.Background()

	// --- Arch P1: Fallback revert requires durable proof that snapshot was applied ---
	t.Run("arch_p1_never_selects_unapplied_or_ambiguous_snapshot", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
		_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

		origX := "# Doc\nsection1: a\nsection2: x\n"
		afterQ := "# Doc\nsection1: a-from-Q\nsection2: x\n"
		rev1Post := "# Doc\nsection1: a\nsection2: y1\n"
		rev2Post := "# Doc\nsection1: a-from-Q\nsection2: y2\n"
		docPath := filepath.Join(wsDir, "docs", "doc.md")
		_ = os.WriteFile(docPath, []byte(afterQ), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "other.md"), []byte("# Other\n"), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

		makeCfg := func(dbName string) config.Config {
			cfg := config.Default()
			cfg.Database.Path = filepath.Join(tmp, dbName)
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			cfg.WriteRoots = []config.RootConfig{{
				ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			}}
			return cfg
		}

		eng1, err := engine.Open(ctx, makeCfg("m1.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng1.Close()

		p1, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-ARCH-P1", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/doc.md", BaseSHA: shaHex(origX), Summary: "rev 1",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,3 +1,3 @@\n # Doc\n section1: a\n-section2: x\n+section2: y1\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Plant interrupted (NEVER applied) rev 1 mirror on disk (no applied_at).
		rev1Mirror, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_unapplied_rev1",
			"proposal_id":     "P-ARCH-P1",
			"patch_rev":       1,
			"patch_sha":       p1.Proposal.PatchSHA,
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(origX),
			"post_sha":        shaHex(rev1Post),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(origX)),
			"created_at":      "2026-11-01T00:00:00Z",
		})
		_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-ARCH-P1--rev1.json"), rev1Mirror, 0o644)

		// SUPERSEDE to rev 2 and apply rev 2 successfully.
		p2, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				Decision: "SUPERSEDE", TargetProposalID: "P-ARCH-P1", BaseSHA: shaHex(afterQ), Summary: "rev 2",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,3 +1,3 @@\n # Doc\n section1: a-from-Q\n-section2: x\n+section2: y2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-ARCH-P1", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: p2.Proposal.PatchRev, ExpectedPatchSHA: p2.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("apply rev 2: err=%v res=%+v", err, res)
		}

		// Independent edit writes rev1Post onto docs/doc.md (matching NEVER-APPLIED rev 1's post_sha!)
		// AND proposal .md metadata is edited (patch_rev: 2 -> 3, target_ref -> ws:docs/other.md).
		_ = os.WriteFile(docPath, []byte(rev1Post), 0o644)
		mdPath := filepath.Join(storeDir, "proposals", "P-ARCH-P1.md")
		origMD, _ := os.ReadFile(mdPath)
		editedMD := strings.Replace(string(origMD), "patch_rev: 2", "patch_rev: 3", 1)
		editedMD = strings.Replace(editedMD, "target_ref: ws:docs/doc.md", "target_ref: ws:docs/other.md", 1)
		editedMD = strings.Replace(editedMD, "target_path: docs/doc.md", "target_path: docs/other.md", 1)
		_ = os.WriteFile(mdPath, []byte(editedMD), 0o644)

		// (a) Existing DB (eng1): sync edited .md -> durable _applied_binding survives;
		//     dry-run AND live revert MUST refuse with ErrConflict and preserve rev1Post!
		if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		for _, dry := range []bool{true, false} {
			if _, err := eng1.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ARCH-P1", Decision: "revert", DryRun: dry, Actor: "guardian-agent",
			}); !errors.Is(err, memory.ErrConflict) {
				t.Fatalf("Arch P1 (existing DB, dry=%v): expected ErrConflict protecting independent edit, got %v", dry, err)
			}
		}
		if got, _ := os.ReadFile(docPath); string(got) != rev1Post {
			t.Fatalf("Arch P1 (existing DB): independent edit was clobbered! got %q", string(got))
		}

		// (b) Fresh rebuilt DB (both rev1 unapplied + rev2 applied mirrors present):
		//     dry-run AND live revert MUST refuse with ErrConflict and preserve rev1Post!
		eng2, err := engine.Open(ctx, makeCfg("m2-fresh.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng2.Close()
		for _, dry := range []bool{true, false} {
			if _, err := eng2.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ARCH-P1", Decision: "revert", DryRun: dry, Actor: "guardian-agent",
			}); !errors.Is(err, memory.ErrConflict) {
				t.Fatalf("Arch P1 (rebuilt DB, dry=%v): expected ErrConflict protecting independent edit, got %v", dry, err)
			}
		}
		if got, _ := os.ReadFile(docPath); string(got) != rev1Post {
			t.Fatalf("Arch P1 (rebuilt DB): independent edit was clobbered! got %q", string(got))
		}

		// (c) Rebuilt DB where rev2 applied mirror is removed, leaving ONLY unapplied rev1 mirror:
		//     dry-run AND live revert MUST STILL refuse with ErrConflict and NEVER select rev1!
		rev2Path := filepath.Join(storeDir, "snapshots", "P-ARCH-P1--rev2.json")
		rev2Raw, err := os.ReadFile(rev2Path)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(rev2Path)
		eng3, err := engine.Open(ctx, makeCfg("m3-only-unapplied.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng3.Close()
		for _, dry := range []bool{true, false} {
			if _, err := eng3.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ARCH-P1", Decision: "revert", DryRun: dry, Actor: "guardian-agent",
			}); !errors.Is(err, memory.ErrConflict) {
				t.Fatalf("Arch P1 (only unapplied rev1 mirror, dry=%v): expected ErrConflict, got %v", dry, err)
			}
		}
		if got, _ := os.ReadFile(docPath); string(got) != rev1Post {
			t.Fatalf("Arch P1 (only unapplied rev1): independent edit was clobbered! got %q", string(got))
		}
		_ = os.WriteFile(rev2Path, rev2Raw, 0o644)

		// (d) Ambiguous applied mirrors (two conflicting applied mirrors at max rev 2):
		//     dry-run AND live revert MUST refuse with ErrConflict even if live file equals rev2Post!
		_ = os.WriteFile(docPath, []byte(rev2Post), 0o644)
		var dupMap map[string]any
		_ = json.Unmarshal(rev2Raw, &dupMap)
		dupMap["snapshot_id"] = "snap_conflicting_rev2"
		dupBytes, _ := json.Marshal(dupMap)
		dupPath := filepath.Join(storeDir, "snapshots", "P-ARCH-P1--rev2-dup.json")
		_ = os.WriteFile(dupPath, dupBytes, 0o644)
		eng4, err := engine.Open(ctx, makeCfg("m4-ambiguous.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng4.Close()
		for _, dry := range []bool{true, false} {
			if _, err := eng4.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ARCH-P1", Decision: "revert", DryRun: dry, Actor: "guardian-agent",
			}); !errors.Is(err, memory.ErrConflict) {
				t.Fatalf("Arch P1 (ambiguous applied mirrors, dry=%v): expected ErrConflict, got %v", dry, err)
			}
		}
		_ = os.Remove(dupPath)

		// (e) Control (#192 preserved): with rev2Post intact on disk and unambiguous rev2 applied proof,
		//     rebuilt DB recovers and reverts cleanly to afterQ despite edited .md!
		if live, err := eng4.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-ARCH-P1", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || live.Status != "reverted" {
			t.Fatalf("Arch P1/#192 control: expected clean revert via durable applied proof, got err=%v res=%+v", err, live)
		}
		if got, _ := os.ReadFile(docPath); string(got) != afterQ {
			t.Fatalf("Arch P1/#192 control: expected afterQ restored, got %q", string(got))
		}
	})

	// --- #199: Killed-apply corrupt mirror at post_sha must NOT blame patch_sha or advise base64-decode ---
	t.Run("199_corrupt_mirror_at_post_sha_reports_integrity_not_patch_sha", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

		orig := "# Doc 199\nline 1\n"
		after := "# Doc 199\nline 1\nline 2\n"
		docPath := filepath.Join(wsDir, "docs", "doc.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, "memory.db")
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()

		pResp, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-199", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "append line 2",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,3 @@\n # Doc 199\n line 1\n+line 2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate killed apply: file is at post_sha, mirror has truncated pre_content_b64!
		_ = os.WriteFile(docPath, []byte(after), 0o644)
		corruptMirror, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_corrupt_199",
			"proposal_id":     "P-199",
			"patch_rev":       1,
			"patch_sha":       pResp.Proposal.PatchSHA,
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(orig),
			"post_sha":        shaHex(after),
			"pre_content_b64": "IyBEb2M=", // truncated valid base64 (wrong sha256)
			"created_at":      "2026-12-01T00:00:00Z",
		})
		mirrorPath := filepath.Join(storeDir, "snapshots", "P-199--rev1.json")
		_ = os.WriteFile(mirrorPath, corruptMirror, 0o644)

		dryResp, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-199", Decision: "approve", ApplyWrite: true, DryRun: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
		})
		if err != nil {
			t.Fatalf("#199 dry-run err: %v", err)
		}
		reason, _ := dryResp.Meta["reason"].(string)
		if dryResp.Meta["would_status"] != "blocked" || !strings.Contains(reason, "corrupt") ||
			strings.Contains(reason, "base64-decode") || strings.Contains(reason, "patch_sha mismatch") {
			t.Fatalf("#199 dry-run reason wrong: meta=%+v", dryResp.Meta)
		}
		_, liveErr := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-199", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
		})
		if !errors.Is(liveErr, memory.ErrConflict) || !strings.Contains(liveErr.Error(), "corrupt") ||
			strings.Contains(liveErr.Error(), "base64-decode") || strings.Contains(liveErr.Error(), "patch_sha mismatch") {
			t.Fatalf("#199 live err wrong: got %v", liveErr)
		}

		// Control: intact mirror with different patch_sha STILL reports patch_sha mismatch!
		mismatchMirror, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_mismatch_199",
			"proposal_id":     "P-199",
			"patch_rev":       1,
			"patch_sha":       "0000000000000000000000000000000000000000000000000000000000000000",
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(orig),
			"post_sha":        shaHex(after),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(orig)),
			"created_at":      "2026-12-01T00:00:00Z",
		})
		_ = os.WriteFile(mirrorPath, mismatchMirror, 0o644)
		dryMis, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-199", Decision: "approve", ApplyWrite: true, DryRun: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pResp.Proposal.PatchSHA, Actor: "guardian-agent",
		})
		if err != nil {
			t.Fatalf("#199 mismatch control dry-run err: %v", err)
		}
		misReason, _ := dryMis.Meta["reason"].(string)
		if dryMis.Meta["would_status"] != "blocked" || !strings.Contains(misReason, "patch_sha mismatch") {
			t.Fatalf("#199 mismatch control: expected patch_sha mismatch, got %+v", dryMis.Meta)
		}
	})
}

func TestRound13_ArchP2_201_202_RootAdoptionAndLegacyRevertRecovery(t *testing.T) {
	ctx := context.Background()

	policyYAML := `
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`

	// --- Arch P2: Preserve preview & live rollback after adopting a runtime root (with & without mirror) ---
	for _, withMirror := range []bool{false, true} {
		name := "arch_p2_adopt_root_rollback_sqlite_only"
		if withMirror {
			name = "arch_p2_adopt_root_rollback_with_mirror"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			wsDir := filepath.Join(tmp, "ws")
			storeDir := filepath.Join(tmp, "store")
			_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
			if withMirror {
				_ = os.MkdirAll(storeDir, 0o755)
			}
			orig := "# Adopted Doc\noriginal-line\n"
			docPath := filepath.Join(wsDir, "docs", "doc.md")
			_ = os.WriteFile(docPath, []byte(orig), 0o644)
			_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

			dbPath := filepath.Join(tmp, "memory.db")
			cfg1 := config.Default()
			cfg1.Database.Path = dbPath
			cfg1.Governance.HumanActors = []string{"alice-op"}
			cfg1.Lifecycle.GuardianLiveApply = true
			if withMirror {
				cfg1.ProposalStore.Dir = storeDir
			}

			eng1, err := engine.Open(ctx, cfg1)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng1.Discover(ctx, memory.DiscoverRequest{
				Mode: "register_root", Actor: "guardian-agent",
				Root: &memory.RootSpec{
					RootID: "rt-ws", Path: wsDir, AccessMode: "read_write",
					DefaultRole: "knowledge", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
				},
			}); err != nil {
				t.Fatalf("register runtime root: %v", err)
			}
			p, err := eng1.Reflect(ctx, memory.ReflectRequest{
				Mode: "propose", Actor: "worker-1",
				Proposal: &memory.ProposalDraft{
					ProposalID: "P-ADOPT", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
					Scope: "docs", TargetRef: "rt-ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "edit on runtime root",
					Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Adopted Doc\n-original-line\n+updated-line\n",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ADOPT", Decision: "approve", ApplyWrite: true,
				ExpectedPatchRev: 1, ExpectedPatchSHA: p.Proposal.PatchSHA, Actor: "guardian-agent",
			}); err != nil || res.Status != "applied" {
				t.Fatalf("apply P-ADOPT: err=%v res=%+v", err, res)
			}
			_ = eng1.Close()

			// Reopen with explicit config root ID "ws" for the same workspace -> adopts rt-ws -> ws!
			cfg2 := cfg1
			cfg2.WriteRoots = []config.RootConfig{{
				ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
				PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			}}
			eng2, err := engine.Open(ctx, cfg2)
			if err != nil {
				t.Fatalf("reopen adopting root: %v", err)
			}
			defer eng2.Close()

			// Dry-run preview MUST succeed and restore orig at adopted root!
			dry, err := eng2.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ADOPT", Decision: "revert", DryRun: true, Actor: "guardian-agent",
			})
			if err != nil || dry.Status != "dry_run" || dry.Meta["restore_sha"] != shaHex(orig) {
				t.Fatalf("Arch P2 (%s): dry-run revert after adoption failed: err=%v res=%+v", name, err, dry)
			}

			if withMirror {
				// Also verify defense-in-depth when a stale shared mirror still carries old "rt-ws":
				mirrorPath := filepath.Join(storeDir, "snapshots", "P-ADOPT--rev1.json")
				rawMir, err := os.ReadFile(mirrorPath)
				if err != nil {
					t.Fatal(err)
				}
				var mMap map[string]any
				_ = json.Unmarshal(rawMir, &mMap)
				if mMap["root_id"] != "ws" {
					t.Fatalf("Arch P2: expected mirror root_id rewritten to 'ws', got %v", mMap["root_id"])
				}
				mMap["root_id"] = "rt-ws"
				staleMir, _ := json.Marshal(mMap)
				_ = os.WriteFile(mirrorPath, staleMir, 0o644)
				if dryStale, err := eng2.Resolve(ctx, memory.ResolveRequest{
					ProposalID: "P-ADOPT", Decision: "revert", DryRun: true, Actor: "guardian-agent",
				}); err != nil || dryStale.Meta["restore_sha"] != shaHex(orig) {
					t.Fatalf("Arch P2: dry-run revert with stale pre-adoption mirror failed: err=%v res=%+v", err, dryStale)
				}
				_ = os.WriteFile(mirrorPath, rawMir, 0o644)

				// Also verify rebuilt fresh DB against the adopted proposal_store succeeds on preview!
				cfgFresh := cfg2
				cfgFresh.Database.Path = filepath.Join(tmp, "fresh-after-adopt.db")
				engFresh, err := engine.Open(ctx, cfgFresh)
				if err != nil {
					t.Fatal(err)
				}
				if dryFresh, err := engFresh.Resolve(ctx, memory.ResolveRequest{
					ProposalID: "P-ADOPT", Decision: "revert", DryRun: true, Actor: "guardian-agent",
				}); err != nil || dryFresh.Meta["restore_sha"] != shaHex(orig) {
					t.Fatalf("Arch P2: fresh DB dry-run revert after adoption failed: err=%v res=%+v", err, dryFresh)
				}
				_ = engFresh.Close()
			}

			// Live revert MUST succeed and restore exact orig bytes!
			live, err := eng2.Resolve(ctx, memory.ResolveRequest{
				ProposalID: "P-ADOPT", Decision: "revert", Actor: "guardian-agent",
			})
			if err != nil || live.Status != "reverted" {
				t.Fatalf("Arch P2 (%s): live revert after adoption failed: err=%v res=%+v", name, err, live)
			}
			if got, _ := os.ReadFile(docPath); string(got) != orig {
				t.Fatalf("Arch P2 (%s): expected exact orig bytes restored, got %q", name, string(got))
			}
		})
	}

	// --- #201 (a) Adopt legacy/unstamped binding once on sync; (b) Guard mergeDiskProposal binding preservation ---
	t.Run("201_adopt_legacy_binding_and_merge_preservation_guard", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		origA := "# Doc 201A\nalpha-orig\n"
		origB := "# Doc 201B\nbeta-orig\n"
		docA := filepath.Join(wsDir, "docs", "a.md")
		docB := filepath.Join(wsDir, "docs", "b.md")
		_ = os.WriteFile(docA, []byte(origA), 0o644)
		_ = os.WriteFile(docB, []byte(origB), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

		dbPath := filepath.Join(tmp, "memory.db")
		cfg := config.Default()
		cfg.Database.Path = dbPath
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()

		stripMirrorStamp := func(pid string) {
			t.Helper()
			mp := filepath.Join(storeDir, "snapshots", pid+"--rev1.json")
			raw, err := os.ReadFile(mp)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			delete(m, "applied_at")
			delete(m, "applied_by")
			out, _ := json.MarshalIndent(m, "", "  ")
			if err := os.WriteFile(mp, out, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// (a) Apply P-201-ADOPT, remove BOTH SQLite _applied_binding AND mirror stamp,
		//     sync once (adopts binding without stamping mirror!), then bump patch_rev in .md.
		pA, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-201-ADOPT", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/a.md", BaseSHA: shaHex(origA), Summary: "edit a",
				Patch: "--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Doc 201A\n-alpha-orig\n+alpha-new\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-201-ADOPT", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pA.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#201a apply: err=%v res=%+v", err, res)
		}
		stripMirrorStamp("P-201-ADOPT")
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var pj string
		_ = rawDB.QueryRow(`SELECT payload_json FROM proposals WHERE proposal_id = 'P-201-ADOPT'`).Scan(&pj)
		var pm map[string]any
		_ = json.Unmarshal([]byte(pj), &pm)
		delete(pm, "_applied_binding")
		cleanPJ, _ := json.Marshal(pm)
		if _, err := rawDB.Exec(`UPDATE proposals SET payload_json = ? WHERE proposal_id = 'P-201-ADOPT'`, string(cleanPJ)); err != nil {
			t.Fatal(err)
		}
		_ = rawDB.Close()

		// One sync adopts _applied_binding without stamping mirror on disk!
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if rawMirAfter, _ := os.ReadFile(filepath.Join(storeDir, "snapshots", "P-201-ADOPT--rev1.json")); strings.Contains(string(rawMirAfter), "applied_at") {
			t.Fatalf("#201a: sync_proposals must NOT stamp mirror file on disk during legacy adoption")
		}
		// Now bump patch_rev: 1 -> 2 in P-201-ADOPT.md; dry-run & live revert MUST restore origA!
		pAMDPath := filepath.Join(storeDir, "proposals", "P-201-ADOPT.md")
		rawPA, _ := os.ReadFile(pAMDPath)
		_ = os.WriteFile(pAMDPath, []byte(strings.Replace(string(rawPA), "patch_rev: 1", "patch_rev: 2", 1)), 0o644)
		if dryA, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-201-ADOPT", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); err != nil || dryA.Meta["restore_sha"] != shaHex(origA) {
			t.Fatalf("#201a: dry-run revert after adopt + patch_rev bump failed: err=%v res=%+v", err, dryA)
		}
		if liveA, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-201-ADOPT", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || liveA.Status != "reverted" {
			t.Fatalf("#201a: live revert after adopt + patch_rev bump failed: err=%v res=%+v", err, liveA)
		}
		if got, _ := os.ReadFile(docA); string(got) != origA {
			t.Fatalf("#201a: expected origA restored, got %q", string(got))
		}

		// (b) Guard mergeDiskProposal binding preservation: apply P-201-MERGE, remove mirror stamp
		//     (leaving SQLite _applied_binding intact!), bump patch_rev in .md, sync, then revert on same machine!
		pB, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-201-MERGE", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/b.md", BaseSHA: shaHex(origB), Summary: "edit b",
				Patch: "--- a/docs/b.md\n+++ b/docs/b.md\n@@ -1,2 +1,2 @@\n # Doc 201B\n-beta-orig\n+beta-new\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-201-MERGE", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pB.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#201b apply: err=%v res=%+v", err, res)
		}
		stripMirrorStamp("P-201-MERGE")
		pBMDPath := filepath.Join(storeDir, "proposals", "P-201-MERGE.md")
		rawPB, _ := os.ReadFile(pBMDPath)
		_ = os.WriteFile(pBMDPath, []byte(strings.Replace(string(rawPB), "patch_rev: 1", "patch_rev: 2", 1)), 0o644)
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if dryB, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-201-MERGE", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); err != nil || dryB.Meta["restore_sha"] != shaHex(origB) {
			t.Fatalf("#201b: mergeDiskProposal binding guard dry-run failed: err=%v res=%+v", err, dryB)
		}
		if liveB, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-201-MERGE", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || liveB.Status != "reverted" {
			t.Fatalf("#201b: mergeDiskProposal binding guard live revert failed: err=%v res=%+v", err, liveB)
		}
		if got, _ := os.ReadFile(docB); string(got) != origB {
			t.Fatalf("#201b: expected origB restored, got %q", string(got))
		}
	})

	// --- #202: Exact mirror of a higher applied rev beats stale older applied record ---
	t.Run("202_higher_rev_exact_mirror_beats_older_applied_record", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		orig := "# Doc 202\nstate: v0\n"
		afterRev1 := "# Doc 202\nstate: v1\n"
		afterRev2 := "# Doc 202\nstate: v2\n"
		docPath := filepath.Join(wsDir, "docs", "doc.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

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

		// Rev 1 applied by current binary -> writes BOTH SQLite _applied_binding (rev 1) AND stamped rev1 mirror!
		eng1, err := engine.Open(ctx, makeCfg("m1.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng1.Close()

		p1, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-202", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "rev 1",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc 202\n-state: v0\n+state: v1\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-202", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p1.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#202 apply rev 1: err=%v res=%+v", err, res)
		}

		// Simulate downgrade to older binary (or lost mirror stamp): proposal reopened at rev 2 and applied
		// leaving an UNSTAMPED exact rev2 mirror, disk at afterRev2, and P-202.md at rev 2 status: applied!
		rev2Patch := "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc 202\n-state: v1\n+state: v2\n"
		rev2PatchSHA := shaHex(rev2Patch)
		_ = os.WriteFile(docPath, []byte(afterRev2), 0o644)
		rev2Mirror, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_rev2_unstamped",
			"proposal_id":     "P-202",
			"patch_rev":       2,
			"patch_sha":       rev2PatchSHA,
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(afterRev1),
			"post_sha":        shaHex(afterRev2),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(afterRev1)),
			"created_at":      "2026-12-02T00:00:00Z",
		})
		_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-202--rev2.json"), rev2Mirror, 0o644)

		mdPath := filepath.Join(storeDir, "proposals", "P-202.md")
		rev2MD := fmt.Sprintf(`---
id: P-202
kind: modify
risk_class: tier1_doc
target_path: docs/doc.md
target_ref: ws:docs/doc.md
root_id: ws
scope: docs
base_sha: %s
patch_rev: 2
patch_sha: %s
signature: rev 2
status: applied
created_by: worker-1
authors:
  - worker-1
applied_by: guardian-agent
created: 2026-12-01T00:00:00Z
---

## Problem

rev 2

## Patch (rev 2)

`+"```diff\n"+rev2Patch+"```\n\n## Discussion\n", shaHex(afterRev1), rev2PatchSHA)
		_ = os.WriteFile(mdPath, []byte(rev2MD), 0o644)

		// 1. Fresh DB (has stamped rev 1 mirror + unstamped exact rev 2 mirror):
		//    dry-run revert MUST select rev 2 and restore afterRev1!
		engFresh, err := engine.Open(ctx, makeCfg("m2-fresh.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer engFresh.Close()
		if dryFresh, err := engFresh.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-202", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); err != nil || dryFresh.Meta["restore_sha"] != shaHex(afterRev1) {
			t.Fatalf("#202 (fresh DB): expected dry-run revert to restore rev2 pre-image (afterRev1), got err=%v res=%+v", err, dryFresh)
		}

		// 2. Existing DB (holds SQLite _applied_binding for rev 1 + stamped rev 1 mirror):
		//    dry-run AND live revert MUST select rev 2 and restore afterRev1!
		if dryM1, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-202", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); err != nil || dryM1.Meta["restore_sha"] != shaHex(afterRev1) {
			t.Fatalf("#202 (existing DB): expected dry-run revert to restore rev2 pre-image (afterRev1), got err=%v res=%+v", err, dryM1)
		}
		if liveM1, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-202", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || liveM1.Status != "reverted" {
			t.Fatalf("#202 (existing DB): expected live revert to restore rev2 pre-image, got err=%v res=%+v", err, liveM1)
		}
		if got, _ := os.ReadFile(docPath); string(got) != afterRev1 {
			t.Fatalf("#202: expected afterRev1 restored, got %q", string(got))
		}
	})
}

func TestRound14_204_205_ArchP2_SafeRetryableRootAdoptionAndCrossMachine(t *testing.T) {
	ctx := context.Background()

	policyYAML := `
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`

	// --- #204 & Arch P2b: Safe disk-preserving root adoption preserves notes, approvals & unblocks pending approve ---
	t.Run("204_arch_p2b_preserves_shared_notes_approvals_and_unblocks_pending_approve", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		origPR := "# PR Doc\npr-v1\n"
		origPA := "# PA Doc\npa-v1\n"
		origPAPP := "# PAPP Doc\npapp-v1\n"
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "pr.md"), []byte(origPR), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "pa.md"), []byte(origPA), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "papp.md"), []byte(origPAPP), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

		makeCfg := func(dbName string, declared bool) config.Config {
			cfg := config.Default()
			cfg.Database.Path = filepath.Join(tmp, dbName)
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			if declared {
				cfg.WriteRoots = []config.RootConfig{{
					ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
					PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
				}}
			}
			return cfg
		}

		// Machine A & Machine B both start with runtime root "rt-ws".
		engA, err := engine.Open(ctx, makeCfg("a.db", false))
		if err != nil {
			t.Fatal(err)
		}
		engB, err := engine.Open(ctx, makeCfg("b.db", false))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range []*engine.CoreEngine{engA, engB} {
			if _, err := e.Discover(ctx, memory.DiscoverRequest{
				Mode: "register_root", Actor: "guardian-agent",
				Root: &memory.RootSpec{
					RootID: "rt-ws", Path: wsDir, AccessMode: "read_write",
					DefaultRole: "knowledge", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
				},
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Machine A proposes PR, PA, and PAPP (applies PAPP).
		pPR, err := engA.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-a",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-204-PR", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "rt-ws:docs/pr.md", BaseSHA: shaHex(origPR), Summary: "edit pr",
				Patch: "--- a/docs/pr.md\n+++ b/docs/pr.md\n@@ -1,2 +1,2 @@\n # PR Doc\n-pr-v1\n+pr-v2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		pPA, err := engA.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-a",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-204-PA", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "rt-ws:docs/pa.md", BaseSHA: shaHex(origPA), Summary: "edit pa",
				Patch: "--- a/docs/pa.md\n+++ b/docs/pa.md\n@@ -1,2 +1,2 @@\n # PA Doc\n-pa-v1\n+pa-v2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		pAPP, err := engA.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-a",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-204-APP", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "rt-ws:docs/papp.md", BaseSHA: shaHex(origPAPP), Summary: "edit papp",
				Patch: "--- a/docs/papp.md\n+++ b/docs/papp.md\n@@ -1,2 +1,2 @@\n # PAPP Doc\n-papp-v1\n+papp-v2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := engA.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-204-APP", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pAPP.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("apply P-204-APP: err=%v res=%+v", err, res)
		}

		// Machine B syncs, adds REINFORCE note to PR, and human approves PA without applying!
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := engB.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-b",
			Proposal: &memory.ProposalDraft{
				Decision: "REINFORCE", TargetProposalID: "P-204-PR",
				Rationale: "Confirmed needed on machine B",
			},
		}); err != nil {
			t.Fatalf("reinforce PR on B: %v", err)
		}
		if res, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-204-PA", Decision: "approve", ApplyWrite: false,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pPA.Proposal.PatchSHA, Actor: "alice-op",
		}); err != nil || res.Status != "approved" {
			t.Fatalf("approve PA on B: err=%v res=%+v", err, res)
		}

		// Arch P2b: Append a same-revision discussion note directly to shared P-204-APP.md after apply!
		appMDPath := filepath.Join(storeDir, "proposals", "P-204-APP.md")
		rawAppMD, err := os.ReadFile(appMDPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appMDPath, append(rawAppMD, []byte("- [2026-12-07T15:00:00Z] (reviewer-b): Post-apply shared audit note\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = engA.Close()
		_ = engB.Close()

		// Both machines adopt rt-ws -> ws (B first, then stale A which never saw B's note/approval!).
		engB2, err := engine.Open(ctx, makeCfg("b.db", true))
		if err != nil {
			t.Fatal(err)
		}
		defer engB2.Close()
		engA2, err := engine.Open(ctx, makeCfg("a.db", true))
		if err != nil {
			t.Fatal(err)
		}
		defer engA2.Close()

		// Verify disk .md files kept ALL shared discussion notes, approvals, AND updated target_ref -> ws!
		prDisk, _ := os.ReadFile(filepath.Join(storeDir, "proposals", "P-204-PR.md"))
		if !strings.Contains(string(prDisk), "Confirmed needed on machine B") || !strings.Contains(string(prDisk), "target_ref: ws:docs/pr.md") {
			t.Fatalf("#204: PR.md lost REINFORCE note or failed to update target_ref:\n%s", string(prDisk))
		}
		paDisk, _ := os.ReadFile(filepath.Join(storeDir, "proposals", "P-204-PA.md"))
		if !strings.Contains(string(paDisk), "status: approved") || !strings.Contains(string(paDisk), "approved_by: alice-op") || !strings.Contains(string(paDisk), "target_ref: ws:docs/pa.md") {
			t.Fatalf("#204: PA.md lost approval pin or failed to update target_ref:\n%s", string(paDisk))
		}
		appDisk, _ := os.ReadFile(appMDPath)
		if !strings.Contains(string(appDisk), "Post-apply shared audit note") || !strings.Contains(string(appDisk), "target_ref: ws:docs/papp.md") {
			t.Fatalf("Arch P2b: P-204-APP.md lost post-apply discussion note or failed to update target_ref:\n%s", string(appDisk))
		}

		// #204 guard: Adopting machine A can now approve its own pending proposal PR cleanly!
		if res, err := engA2.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-204-PR", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pPR.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#204: approving pending proposal after adoption failed: err=%v res=%+v", err, res)
		}

		// Fresh DB rebuilt from shared store sees all preserved metadata and can revert P-204-APP cleanly!
		engFresh, err := engine.Open(ctx, makeCfg("fresh.db", true))
		if err != nil {
			t.Fatal(err)
		}
		defer engFresh.Close()
		if _, err := engFresh.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if live, err := engFresh.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-204-APP", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || live.Status != "reverted" {
			t.Fatalf("Arch P2b: fresh DB revert after adoption failed: err=%v res=%+v", err, live)
		}
		if got, _ := os.ReadFile(filepath.Join(wsDir, "docs", "papp.md")); string(got) != origPAPP {
			t.Fatalf("Arch P2b: expected origPAPP restored, got %q", string(got))
		}
	})

	// --- Arch P2a: Root adoption during proposal_store outage retries cleanly once store returns ---
	t.Run("arch_p2a_store_outage_retry_publication_and_fresh_db_rollback", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		offlineDir := filepath.Join(tmp, "store-offline")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		orig := "# Outage Doc\norig-content\n"
		docPath := filepath.Join(wsDir, "docs", "doc.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

		makeCfg := func(dbName string, declared bool) config.Config {
			cfg := config.Default()
			cfg.Database.Path = filepath.Join(tmp, dbName)
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			if declared {
				cfg.WriteRoots = []config.RootConfig{{
					ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
					PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
				}}
			}
			return cfg
		}

		// Apply P-OUTAGE on runtime root "rt-ws".
		eng1, err := engine.Open(ctx, makeCfg("m1.db", false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng1.Discover(ctx, memory.DiscoverRequest{
			Mode: "register_root", Actor: "guardian-agent",
			Root: &memory.RootSpec{
				RootID: "rt-ws", Path: wsDir, AccessMode: "read_write",
				DefaultRole: "knowledge", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			},
		}); err != nil {
			t.Fatal(err)
		}
		p, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-OUTAGE", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "rt-ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "edit outage doc",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Outage Doc\n-orig-content\n+updated-content\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-OUTAGE", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("apply P-OUTAGE: err=%v res=%+v", err, res)
		}
		_ = eng1.Close()

		// Take proposal_store OFFLINE before opening with config root ID "ws"!
		if err := os.Rename(storeDir, offlineDir); err != nil {
			t.Fatal(err)
		}
		engAdopted, err := engine.Open(ctx, makeCfg("m1.db", true))
		if err != nil {
			t.Fatalf("open adopting during store outage: %v", err)
		}
		defer engAdopted.Close()

		// While offline: diagnose MUST surface pending_root_adoptions AND sync_proposals MUST warn without pruning P-OUTAGE!
		diagOffline, err := engAdopted.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals"}})
		if err != nil || diagOffline.Meta == nil || diagOffline.Meta["pending_root_adoptions"] == nil {
			t.Fatalf("Arch P2a: expected diagnose to surface pending_root_adoptions while store offline, got err=%v meta=%+v", err, diagOffline.Meta)
		}
		syncOffline, err := engAdopted.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"})
		if err != nil {
			t.Fatalf("sync_proposals during outage: %v", err)
		}
		offWarns, _ := syncOffline.Meta["warnings"].([]string)
		sawPendingWarn := false
		for _, w := range offWarns {
			if strings.Contains(w, "pending root adoption") {
				sawPendingWarn = true
			}
		}
		if !sawPendingWarn {
			t.Fatalf("Arch P2a: expected sync_proposals warning while store offline, got %+v", syncOffline.Meta)
		}
		// #248 pt 1: Dry-run revert checks store availability identically to live revert.
		if _, err := engAdopted.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-OUTAGE", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("#248: expected dry-run revert during store outage to fail with ErrConflict, got err=%v", err)
		}

		// Bring proposal_store back ONLINE and run normal sync_proposals!
		if err := os.Rename(offlineDir, storeDir); err != nil {
			t.Fatal(err)
		}
		if _, err := engAdopted.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatalf("sync_proposals after store restored: %v", err)
		}
		diagAfter, err := engAdopted.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"pending_proposals"}})
		if err != nil || (diagAfter.Meta != nil && diagAfter.Meta["pending_root_adoptions"] != nil) {
			t.Fatalf("Arch P2a: expected pending_root_adoptions cleared after recovery sync, got err=%v meta=%+v", err, diagAfter.Meta)
		}

		// Rebuild a BRAND-NEW fresh DB from config + restored store -> preview AND live revert MUST succeed!
		engFresh, err := engine.Open(ctx, makeCfg("fresh-rebuilt.db", true))
		if err != nil {
			t.Fatal(err)
		}
		defer engFresh.Close()
		if dryFresh, err := engFresh.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-OUTAGE", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); err != nil || dryFresh.Meta["restore_sha"] != shaHex(orig) {
			t.Fatalf("Arch P2a: fresh rebuilt DB preview after outage recovery failed: err=%v res=%+v", err, dryFresh)
		}
		if liveFresh, err := engFresh.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-OUTAGE", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || liveFresh.Status != "reverted" {
			t.Fatalf("Arch P2a: fresh rebuilt DB live revert after outage recovery failed: err=%v res=%+v", err, liveFresh)
		}
		if got, _ := os.ReadFile(docPath); string(got) != orig {
			t.Fatalf("Arch P2a: expected exact orig bytes restored on fresh DB, got %q", string(got))
		}
	})

	// --- #205: Cross-machine root adoption does not quarantine same-rev destination transition ---
	t.Run("205_cross_machine_adoption_exempts_recorded_pair_only", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		otherDir := filepath.Join(tmp, "other")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(filepath.Join(otherDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		orig := "# Doc 205\nline-1\n"
		_ = os.WriteFile(filepath.Join(wsDir, "docs", "doc.md"), []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)
		_ = os.WriteFile(filepath.Join(otherDir, "docs", "doc.md"), []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(otherDir, "policy.yaml"), []byte(policyYAML), 0o644)

		makeCfg := func(dbName string, declared bool) config.Config {
			cfg := config.Default()
			cfg.Database.Path = filepath.Join(tmp, dbName)
			cfg.ProposalStore.Dir = storeDir
			cfg.Governance.HumanActors = []string{"alice-op"}
			cfg.Lifecycle.GuardianLiveApply = true
			if declared {
				cfg.WriteRoots = []config.RootConfig{{
					ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
					PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
				}}
			}
			return cfg
		}

		// Machine B registers rt-ws, then adopts rt-ws -> ws BEFORE Machine A creates P-205!
		engB0, err := engine.Open(ctx, makeCfg("b.db", false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engB0.Discover(ctx, memory.DiscoverRequest{
			Mode: "register_root", Actor: "guardian-agent",
			Root: &memory.RootSpec{
				RootID: "rt-ws", Path: wsDir, AccessMode: "read_write",
				DefaultRole: "knowledge", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			},
		}); err != nil {
			t.Fatal(err)
		}
		_ = engB0.Close()
		engB, err := engine.Open(ctx, makeCfg("b.db", true))
		if err != nil {
			t.Fatal(err)
		}
		defer engB.Close()

		// Machine A (still on rt-ws) proposes P-205 targeting rt-ws:docs/doc.md; Machine B syncs it under rt-ws!
		engA0, err := engine.Open(ctx, makeCfg("a.db", false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engA0.Discover(ctx, memory.DiscoverRequest{
			Mode: "register_root", Actor: "guardian-agent",
			Root: &memory.RootSpec{
				RootID: "rt-ws", Path: wsDir, AccessMode: "read_write",
				DefaultRole: "knowledge", PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
			},
		}); err != nil {
			t.Fatal(err)
		}
		p205, err := engA0.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-a",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-205", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "rt-ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "cross-machine adopt",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc 205\n-line-1\n+line-2\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = engA0.Close()

		// Machine B imports P-205 while disk still has rt-ws:docs/doc.md!
		if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}

		// Now Machine A adopts rt-ws -> ws (rewriting P-205.md on disk to ws:docs/doc.md)!
		engA, err := engine.Open(ctx, makeCfg("a.db", true))
		if err != nil {
			t.Fatal(err)
		}
		defer engA.Close()

		// Machine B syncs & approves P-205 (both dry-run and live) -> MUST succeed without destination-changed quarantine!
		if dryB, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-205", Decision: "approve", ApplyWrite: true, DryRun: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p205.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || dryB.Meta["would_status"] != "applied" {
			t.Fatalf("#205: dry-run approve on B after cross-machine adoption failed: err=%v res=%+v", err, dryB)
		}
		if liveB, err := engB.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-205", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p205.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || liveB.Status != "applied" {
			t.Fatalf("#205: live approve on B after cross-machine adoption failed: err=%v res=%+v", err, liveB)
		}

		// Control: Machine C NEVER adopted rt-ws -> same-rev destination edit from other:docs/doc.md to ws:docs/doc.md MUST STILL quarantine!
		cfgC := makeCfg("c.db", true)
		cfgC.WriteRoots = append(cfgC.WriteRoots, config.RootConfig{
			ID: "other", Path: otherDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		})
		engC, err := engine.Open(ctx, cfgC)
		if err != nil {
			t.Fatal(err)
		}
		defer engC.Close()
		pCtrl, err := engC.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-c",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-205-CTRL", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "other:docs/doc.md", BaseSHA: shaHex(orig), Summary: "ctrl",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc 205\n-line-1\n+line-c\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctrlPath := filepath.Join(storeDir, "proposals", "P-205-CTRL.md")
		rawCtrl, _ := os.ReadFile(ctrlPath)
		_ = os.WriteFile(ctrlPath, []byte(strings.Replace(string(rawCtrl), "target_ref: other:docs/doc.md", "target_ref: ws:docs/doc.md", 1)), 0o644)
		if _, err := engC.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-205-CTRL", Decision: "approve", ApplyWrite: true, DryRun: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pCtrl.Proposal.PatchSHA, Actor: "guardian-agent",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("#205 control: un-adopted same-rev destination change must stay quarantined with ErrConflict, got %v", err)
		}
	})
}

func TestRound14_203And206_HigherRevAdoptionAndGuardTests(t *testing.T) {
	ctx := context.Background()

	policyYAML := `
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`

	writeRev2MD := func(mdPath, pid, baseSHA, patchSHA, patchBody string, rev int) {
		t.Helper()
		content := fmt.Sprintf(`---
id: %s
kind: modify
risk_class: tier1_doc
target_path: docs/doc.md
target_ref: ws:docs/doc.md
root_id: ws
scope: docs
base_sha: %s
patch_rev: %d
patch_sha: %s
signature: rev %d
status: applied
created_by: worker-1
authors:
  - worker-1
applied_by: guardian-agent
created: 2026-12-01T00:00:00Z
---

## Problem

rev %d

## Patch (rev %d)

`+"```diff\n"+patchBody+"```\n\n## Discussion\n", pid, baseSHA, rev, patchSHA, rev, rev, rev)
		if err := os.WriteFile(mdPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// --- #203: Older rev-1 binding is upgraded to rev-2 on sync when a single exact rev-2 mirror exists ---
	t.Run("203_sync_upgrades_older_binding_to_higher_rev_exact_mirror", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(storeDir, 0o755)

		orig := "# Doc 203\nstate: v0\n"
		afterRev1 := "# Doc 203\nstate: v1\n"
		afterRev2 := "# Doc 203\nstate: v2\n"
		docPath := filepath.Join(wsDir, "docs", "doc.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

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

		// Machine 1 applies rev 1 -> leaves rev 1 binding + stamped rev 1 mirror.
		eng1, err := engine.Open(ctx, makeCfg("m1.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng1.Close()
		eng2, err := engine.Open(ctx, makeCfg("m2.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer eng2.Close()

		p1, err := eng1.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-203", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "rev 1",
				Patch: "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc 203\n-state: v0\n+state: v1\n",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng1.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-203", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p1.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#203 apply rev 1: err=%v res=%+v", err, res)
		}
		// Machine 2 syncs rev 1 so its DB ALREADY holds rev 1's _applied_binding!
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}

		// Rev 2 is then applied WITHOUT a stamp (e.g. older binary or lost mirror stamp).
		rev2Patch := "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Doc 203\n-state: v1\n+state: v2\n"
		rev2SHA := shaHex(rev2Patch)
		_ = os.WriteFile(docPath, []byte(afterRev2), 0o644)
		rev2MirrorPath := filepath.Join(storeDir, "snapshots", "P-203--rev2.json")
		rev2Mirror, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_203_rev2_unstamped",
			"proposal_id":     "P-203",
			"patch_rev":       2,
			"patch_sha":       rev2SHA,
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(afterRev1),
			"post_sha":        shaHex(afterRev2),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(afterRev1)),
			"created_at":      "2026-12-02T00:00:00Z",
		})
		_ = os.WriteFile(rev2MirrorPath, rev2Mirror, 0o644)
		mdPath := filepath.Join(storeDir, "proposals", "P-203.md")
		writeRev2MD(mdPath, "P-203", shaHex(afterRev1), rev2SHA, rev2Patch, 2)

		// Machine 2 runs ONE sync_proposals -> MUST adopt rev 2 binding without stamping rev2 mirror!
		if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		if rawMir, _ := os.ReadFile(rev2MirrorPath); strings.Contains(string(rawMir), "applied_at") {
			t.Fatalf("#203: sync_proposals must not stamp rev2 mirror on disk")
		}

		// Now bump patch_rev 2 -> 3 in P-203.md (no rev 3 mirror exists).
		// Both dry-run AND live revert on Machine 2 MUST restore afterRev1 (NOT report diverged via rev 1)!
		writeRev2MD(mdPath, "P-203", shaHex(afterRev1), rev2SHA, rev2Patch, 3)
		if dry, err := eng2.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-203", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); err != nil || dry.Meta["restore_sha"] != shaHex(afterRev1) {
			t.Fatalf("#203: dry-run revert on M2 after rev2 adopt + rev bump failed: err=%v res=%+v", err, dry)
		}
		if live, err := eng2.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-203", Decision: "revert", Actor: "guardian-agent",
		}); err != nil || live.Status != "reverted" {
			t.Fatalf("#203: live revert on M2 after rev2 adopt + rev bump failed: err=%v res=%+v", err, live)
		}
		if got, _ := os.ReadFile(docPath); string(got) != afterRev1 {
			t.Fatalf("#203: expected afterRev1 restored, got %q", string(got))
		}
	})

	// --- #206 Guards: cover all four previously unguarded #201/#202/#203 conditions ---
	t.Run("206_guards_for_201_ambiguity_203_equal_rev_keep_and_202_force_and_patch_sha", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		storeDir := filepath.Join(tmp, "store")
		_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
		_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
		_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

		orig := "# Guard Doc\nstate: v0\n"
		afterRev1 := "# Guard Doc\nstate: v1\n"
		afterRev2 := "# Guard Doc\nstate: v2\n"
		docPath := filepath.Join(wsDir, "docs", "doc.md")
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		_ = os.WriteFile(filepath.Join(wsDir, "policy.yaml"), []byte(policyYAML), 0o644)

		dbPath := filepath.Join(tmp, "memory.db")
		cfg := config.Default()
		cfg.Database.Path = dbPath
		cfg.ProposalStore.Dir = storeDir
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.Lifecycle.GuardianLiveApply = true
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge",
			PromotionPolicy: "guardian", PolicyFile: "policy.yaml",
		}}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()

		// Guard 1 (#201): Two exact rev-1 mirrors naming DIFFERENT snapshot_ids -> MUST NOT adopt binding!
		rev1Patch := "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Guard Doc\n-state: v0\n+state: v1\n"
		rev1SHA := shaHex(rev1Patch)
		_ = os.WriteFile(docPath, []byte(afterRev1), 0o644)
		writeRev2MD(filepath.Join(storeDir, "proposals", "P-206-AMB.md"), "P-206-AMB", shaHex(orig), rev1SHA, rev1Patch, 1)
		for name, snapID := range map[string]string{
			"P-206-AMB--rev1.json": "snap_amb_a",
			"P-206-AMB.json":       "snap_amb_b",
		} {
			m, _ := json.Marshal(map[string]any{
				"snapshot_id":     snapID,
				"proposal_id":     "P-206-AMB",
				"patch_rev":       1,
				"patch_sha":       rev1SHA,
				"root_id":         "ws",
				"rel_path":        "docs/doc.md",
				"existed":         true,
				"pre_sha":         shaHex(orig),
				"post_sha":        shaHex(afterRev1),
				"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(orig)),
				"created_at":      "2026-12-01T00:00:00Z",
			})
			_ = os.WriteFile(filepath.Join(storeDir, "snapshots", name), m, 0o644)
		}
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		// Bump patch_rev 1 -> 2 in P-206-AMB.md: since no binding was adopted, revert MUST fail with ErrConflict!
		writeRev2MD(filepath.Join(storeDir, "proposals", "P-206-AMB.md"), "P-206-AMB", shaHex(orig), rev1SHA, rev1Patch, 2)
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-206-AMB", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("#206 guard 1 (#201 ambiguity): expected ErrConflict when two distinct snapshots match, got %v", err)
		}

		// Guard 2 (#203): Existing binding at rev >= candidate rev is preserved (NOT overwritten by an unstamped equal-rev mirror)!
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		pKeep, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-206-KEEP", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "keep existing binding",
				Patch: rev1Patch,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		applyKeep, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-206-KEEP", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: pKeep.Proposal.PatchSHA, Actor: "guardian-agent",
		})
		if err != nil || applyKeep.Status != "applied" {
			t.Fatalf("#206 guard 2 apply: err=%v res=%+v", err, applyKeep)
		}
		// Replace rev1 mirror on disk with a DIFFERENT unstamped snapshot_id at the same rev 1.
		altMir, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_other_same_rev1",
			"proposal_id":     "P-206-KEEP",
			"patch_rev":       1,
			"patch_sha":       pKeep.Proposal.PatchSHA,
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(orig),
			"post_sha":        shaHex(afterRev1),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(orig)),
			"created_at":      "2026-12-01T00:00:00Z",
		})
		_ = os.WriteFile(filepath.Join(storeDir, "snapshots", "P-206-KEEP--rev1.json"), altMir, 0o644)
		if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
			t.Fatal(err)
		}
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var keepPJ string
		_ = rawDB.QueryRow(`SELECT payload_json FROM proposals WHERE proposal_id = 'P-206-KEEP'`).Scan(&keepPJ)
		_ = rawDB.Close()
		if !strings.Contains(keepPJ, applyKeep.SnapshotID) || strings.Contains(keepPJ, "snap_other_same_rev1") {
			t.Fatalf("#206 guard 2 (#203 keep existing equal rev): binding was overwritten! payload=%s want=%s", keepPJ, applyKeep.SnapshotID)
		}

		// Guards 3 & 4 (#202): Mixed rev-1 stamped + rev-2 unstamped exact mirror:
		//   - Guard 3: --force MUST NOT take the #202 unstamped rev-2 shortcut (returns ErrConflict)!
		//   - Guard 4: rev-2 mirror with mismatched patch_sha MUST NOT be selected by #202 (returns ErrConflict)!
		_ = os.WriteFile(docPath, []byte(orig), 0o644)
		p202G, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "propose", Actor: "worker-1",
			Proposal: &memory.ProposalDraft{
				ProposalID: "P-206-202G", Kind: "file_patch", ChangeKind: "modify", RiskClass: "tier1_doc",
				Scope: "docs", TargetRef: "ws:docs/doc.md", BaseSHA: shaHex(orig), Summary: "rev 1",
				Patch: rev1Patch,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-206-202G", Decision: "approve", ApplyWrite: true,
			ExpectedPatchRev: 1, ExpectedPatchSHA: p202G.Proposal.PatchSHA, Actor: "guardian-agent",
		}); err != nil || res.Status != "applied" {
			t.Fatalf("#206 guard 3/4 apply rev 1: err=%v res=%+v", err, res)
		}
		rev2Patch := "--- a/docs/doc.md\n+++ b/docs/doc.md\n@@ -1,2 +1,2 @@\n # Guard Doc\n-state: v1\n+state: v2\n"
		rev2SHA := shaHex(rev2Patch)
		_ = os.WriteFile(docPath, []byte(afterRev2), 0o644)
		writeRev2MD(filepath.Join(storeDir, "proposals", "P-206-202G.md"), "P-206-202G", shaHex(afterRev1), rev2SHA, rev2Patch, 2)
		rev2MirPath := filepath.Join(storeDir, "snapshots", "P-206-202G--rev2.json")
		exactRev2Mir, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_206_rev2_exact",
			"proposal_id":     "P-206-202G",
			"patch_rev":       2,
			"patch_sha":       rev2SHA,
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(afterRev1),
			"post_sha":        shaHex(afterRev2),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(afterRev1)),
			"created_at":      "2026-12-02T00:00:00Z",
		})
		_ = os.WriteFile(rev2MirPath, exactRev2Mir, 0o644)

		// Guard 3: human --force dry-run (before syncing rev2 binding) MUST refuse with ErrConflict!
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-206-202G", Decision: "revert", DryRun: true, Force: true, Actor: "alice-op",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("#206 guard 3 (#202 --force): expected ErrConflict on --force when durable rev 1 conflicts with rev 2, got %v", err)
		}

		// Guard 4: rev-2 mirror with DIFFERENT patch_sha MUST NOT be selected by non-force #202 (returns ErrConflict)!
		wrongSHAMir, _ := json.Marshal(map[string]any{
			"snapshot_id":     "snap_206_rev2_wrongsha",
			"proposal_id":     "P-206-202G",
			"patch_rev":       2,
			"patch_sha":       "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			"root_id":         "ws",
			"rel_path":        "docs/doc.md",
			"existed":         true,
			"pre_sha":         shaHex(afterRev1),
			"post_sha":        shaHex(afterRev2),
			"pre_content_b64": base64.StdEncoding.EncodeToString([]byte(afterRev1)),
			"created_at":      "2026-12-02T00:00:00Z",
		})
		_ = os.WriteFile(rev2MirPath, wrongSHAMir, 0o644)
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-206-202G", Decision: "revert", DryRun: true, Actor: "guardian-agent",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("#206 guard 4 (#202 patch_sha): expected ErrConflict when rev 2 mirror patch_sha mismatches, got %v", err)
		}
	})
}
