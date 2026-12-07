package engine_test

import (
	"context"
	"database/sql"
	"errors"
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
    quorum: 1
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

	// 1. read_only writable root: refuses approve (both with & without ApplyWrite) even for configured human;
	//    allows reject by configured human (and refuses reject by non-human).
	pRO := makeProp("P-RO-1", "ro:doc.md", "doc.md")
	for _, applyW := range []bool{false, true} {
		if _, err := eng.Resolve(ctx, memory.ResolveRequest{
			ProposalID: pRO.ProposalID, Decision: "approve", ApplyWrite: applyW, Actor: "alice-op",
		}); err == nil {
			t.Fatalf("P1: read_only root allowed approve (apply_write=%v)", applyW)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(roDir, "doc.md")); string(got) != orig {
		t.Fatalf("P1: read_only file was modified: %q", string(got))
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pRO.ProposalID, Decision: "reject", Actor: "guardian-agent",
	}); err == nil {
		t.Fatalf("P1: read_only root allowed non-human reject")
	}
	if res, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: pRO.ProposalID, Decision: "reject", Actor: "alice-op",
	}); err != nil || res.Status != "rejected" {
		t.Fatalf("P1: read_only root should allow human reject, got err=%v res=%+v", err, res)
	}

	// 2. pr_only writable root: refuses ApplyWrite=true even for configured human;
	//    refuses approve by non-human; allows approve (ApplyWrite=false) by configured human.
	pPR := makeProp("P-PR-1", "pr:doc.md", "doc.md")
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
    quorum: 1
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
    quorum: 1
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

	// Host B syncs proposals/snapshots from shared proposal_store.
	if _, err := engB.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// Inject a transient update failure on Host B's DB to verify failure does NOT
	// advance content_hash and keeps the target visibly "modified" for retry.
	hostBDB, err := sql.Open("sqlite", filepath.Join(tmp, "hostB.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer hostBDB.Close()
	if _, err := hostBDB.Exec(`CREATE TRIGGER fail_target_update BEFORE UPDATE ON knowledge_targets BEGIN SELECT RAISE(ABORT, 'simulated reindex failure'); END;`); err != nil {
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

func TestArchReview_QuorumRemovalUpgradeAndLegacyRevert(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "legacy-ws")
	storeDir := filepath.Join(tmp, "proposal-store")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "proposals"), 0o755)
	_ = os.MkdirAll(filepath.Join(storeDir, "snapshots"), 0o755)

	// 1. config.Load MUST reject both promotion_policy: quorum and lifecycle.quorum_live_apply.
	badQuorumPolicyCfg := filepath.Join(tmp, "quorum-policy.yaml")
	_ = os.WriteFile(badQuorumPolicyCfg, []byte("version: 1\nwrite_roots:\n  - id: w\n    path: "+wsDir+"\n    promotion_policy: quorum\n"), 0o644)
	if _, err := config.Load(badQuorumPolicyCfg); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected config.Load to reject promotion_policy: quorum with migration hint, got %v", err)
	}

	badQuorumFlagCfg := filepath.Join(tmp, "quorum-flag.yaml")
	_ = os.WriteFile(badQuorumFlagCfg, []byte("version: 1\nlifecycle:\n  quorum_live_apply: false\n"), 0o644)
	if _, err := config.Load(badQuorumFlagCfg); err == nil || !strings.Contains(err.Error(), "quorum_live_apply") {
		t.Fatalf("expected config.Load to reject lifecycle.quorum_live_apply with migration hint, got %v", err)
	}

	// 2. Seed a clean v6 DB first, then inject a pre-existing legacy quorum root +
	//    1 open proposal + 1 applied proposal with file_snapshots row to simulate upgrading
	//    an existing pre-Phase-B database!
	dbPath := filepath.Join(tmp, "legacy-quorum.db")
	origA := "# Doc A\nold a\n"
	origB := "# Doc B\noriginal b\n"
	appliedB := "# Doc B\napplied by legacy quorum\n"
	docAPath := filepath.Join(wsDir, "docs", "a.md")
	docBPath := filepath.Join(wsDir, "docs", "b.md")
	_ = os.WriteFile(docAPath, []byte(origA), 0o644)
	_ = os.WriteFile(docBPath, []byte(appliedB), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "guardian-policy.yaml"), []byte(`
risk_classes:
  tier1_doc:
    max_diff_lines: 50
path_rules:
  - glob: "docs/**"
    risk_class: tier1_doc
`), 0o644)

	initCfg := config.Default()
	initCfg.Database.Path = dbPath
	initCfg.Governance.HumanActors = []string{"alice-op"}
	initCfg.ProposalStore.Dir = storeDir
	engInit, err := engine.Open(ctx, initCfg)
	if err != nil {
		t.Fatal(err)
	}
	// Verify runtime register_root & upsert_target reject quorum.
	if _, err := engInit.Discover(ctx, memory.DiscoverRequest{
		Mode:  "register_root",
		Actor: "alice-op",
		Root:  &memory.RootSpec{RootID: "q", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "quorum"},
	}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("expected register_root quorum -> ErrInvalidInput, got %v", err)
	}
	// Verify settle_quorum returns explicit ErrInvalidInput.
	if _, err := engInit.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum"}); !errors.Is(err, memory.ErrInvalidInput) {
		t.Fatalf("expected mode=settle_quorum -> ErrInvalidInput, got %v", err)
	}
	_ = engInit.Close()

	// Seed legacy DB rows directly (proving SQLite CHECK constraint still accepts 'quorum').
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	nowTS := "2026-11-01T12:00:00Z"
	if _, err := rawDB.Exec(`
		INSERT INTO knowledge_roots (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, exclude_paths_json, origin, status, created_at, updated_at)
		VALUES ('legacy-q', ?, 'read_write', 'knowledge', 'quorum', '', '[]', 'runtime', 'active', ?, ?)`,
		wsDir, nowTS, nowTS,
	); err != nil {
		t.Fatalf("SQLite CHECK constraint must retain 'quorum' for upgrade safety: %v", err)
	}
	if _, err := rawDB.Exec(`
		INSERT INTO proposals (proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path, base_sha, patch_rev, summary, rationale, payload_json, status, created_by, created_at)
		VALUES
		  ('P-LEG-OPEN', 'file_patch', 'modify', '', 'docs', 'legacy-q:docs/a.md', 'docs/a.md', ?, 1, 'legacy open', 'test', ?, 'pending', 'worker-1', ?),
		  ('P-LEG-APPLIED', 'file_patch', 'modify', '', 'docs', 'legacy-q:docs/b.md', 'docs/b.md', ?, 1, 'legacy applied', 'test', '{}', 'applied', 'worker-1', ?)`,
		shaHex(origA),
		`{"patch":"--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1,2 +1,2 @@\n # Doc A\n-old a\n+new a\n"}`,
		nowTS,
		shaHex(origB),
		nowTS,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		UPDATE proposals SET snapshot_id = 'snap_legacy_1', applied_by = 'curator-cli' WHERE proposal_id = 'P-LEG-APPLIED'`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		INSERT INTO file_snapshots (snapshot_id, proposal_id, root_id, rel_path, existed, pre_sha, post_sha, pre_content, created_at)
		VALUES ('snap_legacy_1', 'P-LEG-APPLIED', 'legacy-q', 'docs/b.md', 1, ?, ?, ?, ?)`,
		shaHex(origB), shaHex(appliedB), []byte(origB), nowTS,
	); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// 3. Open upgraded DB: MUST open cleanly, emit ConfigWarnings for legacy-q,
	//    HARD-FORBID approve/apply, and allow configured human_actors to reject & revert!
	engUp, err := engine.Open(ctx, initCfg)
	if err != nil {
		t.Fatalf("opening legacy quorum DB must succeed cleanly: %v", err)
	}
	defer engUp.Close()

	warns := engUp.ConfigWarnings(ctx)
	foundLegacyWarn := false
	for _, w := range warns {
		if strings.Contains(w, "legacy-q") && strings.Contains(w, "quorum") {
			foundLegacyWarn = true
		}
	}
	if !foundLegacyWarn {
		t.Fatalf("expected ConfigWarnings to flag legacy quorum root, got %v", warns)
	}

	// approve/apply MUST be hard-forbidden for BOTH guardian and human (never silently adopt writes!).
	for _, actor := range []string{"guardian-agent", "alice-op"} {
		if _, err := engUp.Resolve(ctx, memory.ResolveRequest{
			ProposalID: "P-LEG-OPEN", Decision: "approve", ApplyWrite: true, Actor: actor, SkipSync: true,
		}); !errors.Is(err, memory.ErrForbidden) {
			t.Fatalf("expected legacy quorum approve/apply forbidden for %q, got %v", actor, err)
		}
	}
	// Non-human CANNOT reject or revert legacy quorum proposals.
	if _, err := engUp.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-LEG-OPEN", Decision: "reject", Actor: "guardian-agent", SkipSync: true,
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("expected non-human reject forbidden on legacy quorum root, got %v", err)
	}
	if _, err := engUp.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-LEG-APPLIED", Decision: "revert", Actor: "guardian-agent", SkipSync: true,
	}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("expected non-human revert forbidden on legacy quorum root, got %v", err)
	}

	// Configured human CAN reject open legacy proposal AND revert already-applied legacy proposal!
	if res, err := engUp.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-LEG-OPEN", Decision: "reject", Reason: "retiring quorum", Actor: "alice-op", SkipSync: true,
	}); err != nil || res.Status != "rejected" {
		t.Fatalf("expected human reject on legacy quorum root to succeed, got err=%v res=%+v", err, res)
	}
	if res, err := engUp.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-LEG-APPLIED", Decision: "revert", Reason: "rollback legacy quorum write", Actor: "alice-op", SkipSync: true,
	}); err != nil || res.Status != "reverted" {
		t.Fatalf("expected human revert on legacy quorum root to succeed, got err=%v res=%+v", err, res)
	}
	if gotB, _ := os.ReadFile(docBPath); string(gotB) != origB {
		t.Fatalf("legacy quorum revert did not restore original bytes: got %q, want %q", string(gotB), origB)
	}
	_ = engUp.Close()

	// 4. Explicitly migrating legacy-q to guardian in config clears the warning and restores normal workflow!
	migratedCfg := initCfg
	migratedCfg.Lifecycle.GuardianLiveApply = true
	migratedCfg.WriteRoots = []config.RootConfig{{
		ID:              "legacy-q",
		Path:            wsDir,
		AccessMode:      "read_write",
		PromotionPolicy: "guardian",
		PolicyFile:      "guardian-policy.yaml",
	}}
	engMig, err := engine.Open(ctx, migratedCfg)
	if err != nil {
		t.Fatalf("open migrated guardian config: %v", err)
	}
	defer engMig.Close()
	for _, w := range engMig.ConfigWarnings(ctx) {
		if strings.Contains(w, "legacy-q") {
			t.Fatalf("expected legacy quorum warning cleared after migrating to guardian, got %v", w)
		}
	}
}
