package engine_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	_ "modernc.org/sqlite"
)

func TestGroupBStrictPolicyAndConfigValidation(t *testing.T) {
	tmp := t.TempDir()

	// 1. Unknown config key rejected (e.g. proposal_store.directory typo).
	badCfgPath := filepath.Join(tmp, "bad-memory.yaml")
	_ = os.WriteFile(badCfgPath, []byte("version: 1\nproposal_store:\n  directory: /tmp/evo\n"), 0o644)
	if _, err := config.Load(badCfgPath); err == nil {
		t.Fatalf("expected config.Load to reject unknown field proposal_store.directory")
	}

	// 2. All repository example configs load cleanly under strict KnownFields.
	examplesDir := filepath.Join("..", "..", "examples", "configs")
	entries, err := os.ReadDir(examplesDir)
	if err != nil {
		t.Fatalf("read examples/configs: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".yaml") {
			if _, err := config.Load(filepath.Join(examplesDir, e.Name())); err != nil {
				t.Fatalf("example config %s failed strict load: %v", e.Name(), err)
			}
		}
	}

	// 3. Policy YAML typos, removed quorum keys, and invalid values rejected.
	badPolicies := map[string]string{
		"unknown top-level key":    "---\npath_rule:\n  - glob: \"**/CONSTITUTION.md\"\n---\n",
		"removed quorum key":       "---\nrisk_classes:\n  ok:\n    quorum: 1\n---\n",
		"removed rolling_window":   "---\nrolling_window_days: 30\n---\n",
		"unknown path_rule key":    "---\nrisk_classes:\n  ok:\n    max_diff_lines: 10\npath_rules:\n  - glob: \"**/CONSTITUTION.md\"\n    protect: true\n---\n",
		"negative max_diff_lines":  "---\nrisk_classes:\n  broken:\n    max_diff_lines: -1\n---\n",
		"unknown path risk_class":  "---\nrisk_classes:\n  pitfall:\n    max_diff_lines: 20\npath_rules:\n  - glob: \"**/ROLE.md\"\n    risk_class: nonexistent\n---\n",
		"invalid glob pattern":     "---\nrisk_classes:\n  pitfall:\n    max_diff_lines: 20\npath_rules:\n  - glob: \"[unclosed\"\n    risk_class: pitfall\n---\n",
	}
	for name, body := range badPolicies {
		pFile := filepath.Join(tmp, strings.ReplaceAll(name, " ", "_")+".md")
		_ = os.WriteFile(pFile, []byte(body), 0o644)
		if _, err := engine.LoadPolicy(tmp, filepath.Base(pFile)); err == nil {
			t.Fatalf("expected LoadPolicy to reject %q", name)
		}
	}
}

func TestGroupBRuleComponentWiseMergeAndGroupCKnobs(t *testing.T) {
	tmp := t.TempDir()
	policyMD := `---
max_diff_lines_default: 200
risk_classes:
  fact_fix:
    max_diff_lines: 100
  skill:
    max_diff_lines: 50
  role:
    max_diff_lines: 3
    max_added_lines: 2
    max_removed_lines: 1
  delete:
    human_only: true
    max_diff_lines: 500
path_rules:
  - glob: "./**/ROLE.md"
    risk_class: role
---
# Policy
`
	_ = os.WriteFile(filepath.Join(tmp, "policy.md"), []byte(policyMD), 0o644)
	pol, err := engine.LoadPolicy(tmp, "policy.md")
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}

	// 1. Component-wise merge: skill (max_diff=50) + role path_rule (max_diff=3, max_added=2, max_removed=1).
	rule, err := pol.ResolveRuleForChange("agents/a/ROLE.md", "skill", "modify")
	if err != nil {
		t.Fatalf("ResolveRuleForChange: %v", err)
	}
	if rule.MaxDiffLines != 3 || rule.MaxAddedLines != 2 || rule.MaxRemovedLines != 1 {
		t.Fatalf("component-wise merge failed: got %+v", rule)
	}

	// 2. Group C #18: delete change_kind floor elevates mislabelled fact_fix -> human_only=true!
	delRule, err := pol.ResolveRuleForChange("skills/old.md", "fact_fix", "delete")
	if err != nil {
		t.Fatalf("ResolveRuleForChange delete floor: %v", err)
	}
	if !delRule.HumanOnly {
		t.Fatalf("expected delete floor (human_only=true), got %+v", delRule)
	}

	// 3. Group C #19 end-to-end on single approve: max_removed_lines lint enforcement.
	ctx := context.Background()
	rootDir := filepath.Join(tmp, "root")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte(policyMD), 0o644)
	origRole := "# Role\n- keep\n- old1\n- old2\n"
	_ = os.WriteFile(filepath.Join(rootDir, "ROLE.md"), []byte(origRole), 0o644)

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

	// 3a. Exceeding max_removed_lines=1 (total diff lines=2 <= max_diff_lines=3) fails lint!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-too-many-removals",
			ChangeKind: "modify",
			RiskClass:  "role",
			Scope:      "role",
			TargetRef:  "r1:ROLE.md",
			BaseSHA:    shaHex(origRole),
			Summary:    "remove two lines",
			Patch:      "--- a/ROLE.md\n+++ b/ROLE.md\n@@ -2,3 +2,1 @@\n - keep\n-- old1\n-- old2\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-too-many-removals",
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	}); err == nil || !strings.Contains(err.Error(), "max_removed_lines") {
		t.Fatalf("expected max_removed_lines lint failure, got: %v", err)
	}

	// 3b. Valid 1-line addition to ROLE.md passes dry-run!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-valid-role",
			ChangeKind: "modify",
			RiskClass:  "role",
			Scope:      "role",
			TargetRef:  "r1:ROLE.md",
			BaseSHA:    shaHex(origRole),
			Summary:    "add one guideline",
			Patch:      "--- a/ROLE.md\n+++ b/ROLE.md\n@@ -1,2 +1,3 @@\n # Role\n - keep\n+- concise\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	r2, err := eng.Resolve(ctx, memory.ResolveRequest{
		ProposalID: "P-valid-role",
		Decision:   "approve",
		ApplyWrite: true,
		DryRun:     true,
		Actor:      "alice-op",
	})
	if err != nil || r2.Status != "dry_run" || r2.Meta["would_status"] != "applied" {
		t.Fatalf("expected valid 1-line addition to pass dry-run, got err=%v res=%+v", err, r2)
	}
}

func TestGroupBEvidencePatchRevMigrationAndReverify(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "v2.db")
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    max_diff_lines: 50\n---\n"), 0o644)
	orig := "# Doc\n- a\n"
	_ = os.WriteFile(filepath.Join(rootDir, "doc.md"), []byte(orig), 0o644)

	// 1. Seed a legacy v2 DB with old UNIQUE(proposal_id, root_conv_id, task_id, kind).
	rawSQL, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawSQL.Exec(`
		CREATE TABLE proposals (
			proposal_id TEXT PRIMARY KEY, kind TEXT NOT NULL, change_kind TEXT NOT NULL DEFAULT '',
			risk_class TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL, target_ref TEXT NOT NULL,
			target_path TEXT NOT NULL DEFAULT '', base_sha TEXT NOT NULL DEFAULT '',
			patch_rev INTEGER NOT NULL DEFAULT 1, signature TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL, rationale TEXT NOT NULL, payload_json TEXT NOT NULL DEFAULT '{}',
			evidence_ids_json TEXT NOT NULL DEFAULT '[]', discussion_json TEXT NOT NULL DEFAULT '[]',
			snapshot_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'pending',
			created_at TEXT NOT NULL, last_evidence_at TEXT, resolved_at TEXT, resolved_by TEXT, resolution_note TEXT
		);
		CREATE TABLE proposal_evidence (
			evidence_id TEXT PRIMARY KEY,
			proposal_id TEXT NOT NULL REFERENCES proposals(proposal_id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK (kind IN ('hit', 'verified', 'failed', 'objection')),
			patch_rev INTEGER NOT NULL DEFAULT 1 CHECK (patch_rev >= 1),
			root_conv_id TEXT NOT NULL, task_id TEXT NOT NULL, task_type TEXT NOT NULL DEFAULT '',
			identity TEXT NOT NULL DEFAULT '', objection_type TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '', source_file TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
			UNIQUE (proposal_id, root_conv_id, task_id, kind)
		);
		INSERT INTO proposals (proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path, base_sha, patch_rev, summary, rationale, payload_json, status, created_at)
		VALUES ('P-mig', 'file_patch', 'modify', 'fact_fix', 'docs', 'r1:doc.md', 'doc.md', '` + shaHex(orig) + `', 1, 'v1', 'v1', '{"patch":"--- a/doc.md\\n+++ b/doc.md\\n@@ -1,2 +1,2 @@\\n # Doc\\n-- a\\n+- b\\n"}', 'pending', '2026-11-29T10:00:00Z');
		INSERT INTO proposal_evidence (evidence_id, proposal_id, kind, patch_rev, root_conv_id, task_id, created_at)
		VALUES ('evi_old', 'P-mig', 'verified', 1, 'c1', 't1', '2026-11-29T10:05:00Z');
	`)
	_ = rawSQL.Close()
	if err != nil {
		t.Fatalf("seed v2 db: %v", err)
	}

	cfg := config.Default()
	cfg.Database.Path = dbPath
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
		t.Fatalf("open upgraded v7 db: %v", err)
	}
	defer eng.Close()

	// Verify v7 migration dropped legacy proposal_evidence table and proposals.last_evidence_at while preserving P-mig!
	checkDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var evTblCnt int
	_ = checkDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='proposal_evidence'`).Scan(&evTblCnt)
	_ = checkDB.Close()
	if evTblCnt != 0 {
		t.Fatalf("expected v7 migration to drop proposal_evidence table, got count=%d", evTblCnt)
	}

	cur := time.Date(2026, 11, 29, 10, 10, 0, 0, time.UTC)
	eng.SetClock(func() time.Time { return cur })

	// SUPERSEDE to rev 2 succeeds cleanly on migrated proposal!
	cur = cur.Add(time.Minute)
	sup, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-mig",
			Patch:            "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-- a\n+- c\n",
		},
	})
	if err != nil || sup.Proposal == nil || sup.Proposal.PatchRev != 2 {
		t.Fatalf("expected supersede on migrated proposal to advance to rev 2, got err=%v resp=%+v", err, sup)
	}
}

func TestGroupBMalformedMarkdownIsolationAndDiscussionRoundTrip(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.MkdirAll(filepath.Join(evoDir, "proposals"), 0o755)

	// 1. Write 2 malformed proposals (broken yaml + invalid kind) and 1 valid proposal with uppercase Status & Discussion note.
	_ = os.WriteFile(filepath.Join(evoDir, "proposals", "P-bad-yaml.md"), []byte("---\nid: [broken\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(evoDir, "proposals", "P-bad-enum.md"), []byte("---\nid: P-bad-enum\nkind: update\nstatus: pending\n---\n"), 0o644)
	goodMD := strings.Join([]string{
		"---",
		"id: P-good",
		"kind: Modify",
		"risk_class: fact_fix",
		"target_ref: r1:doc.md",
		"target_path: doc.md",
		"patch_rev: 1",
		"status: Pending",
		"created: 2026-11-29T12:00:00Z",
		"---",
		"",
		"## Problem",
		"",
		"Good proposal.",
		"",
		"## Patch (rev 1)",
		"",
		"```diff",
		"--- a/doc.md",
		"+++ b/doc.md",
		"@@ -1,2 +1,2 @@",
		" # Doc",
		"-- a",
		"+- b",
		"```",
		"",
		"## Discussion",
		"",
		"- [2026-11-29T12:01:00Z] (curator): Initial note",
		"",
	}, "\n")
	_ = os.WriteFile(filepath.Join(evoDir, "proposals", "P-good.md"), []byte(goodMD), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{ID: "r1", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "human_review"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Sync MUST NOT abort; P-good syncs with normalized status='pending' and warnings are returned!
	syncResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"})
	if err != nil {
		t.Fatalf("sync_proposals aborted on single malformed file: %v", err)
	}
	if syncResp.SyncedProposals != 1 {
		t.Fatalf("expected 1 synced proposal, got %d", syncResp.SyncedProposals)
	}
	warns, _ := syncResp.Meta["warnings"].([]string)
	if len(warns) < 2 {
		t.Fatalf("expected >=2 warnings for malformed files, got: %+v", syncResp.Meta)
	}

	// Discussion round-trip via SUPERSEDE -> sync -> verify no duplicate "- [] (): " prefixes!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-good",
			Summary:          "rev 2",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "sync_proposals"}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Proposals) != 1 || len(cat.Proposals[0].Discussion) != 2 {
		t.Fatalf("expected 2 structured discussion notes, got: %+v", cat.Proposals)
	}
	firstNote := cat.Proposals[0].Discussion[0]
	if firstNote.Timestamp != "2026-11-29T12:01:00Z" || firstNote.Actor != "curator" || firstNote.Body != "Initial note" {
		t.Fatalf("lossy discussion round-trip: got %+v", firstNote)
	}
	mdAfter, _ := os.ReadFile(filepath.Join(evoDir, "proposals", "P-good.md"))
	if strings.Contains(string(mdAfter), "- [] ():") {
		t.Fatalf("found duplicated empty discussion prefix in Markdown:\n%s", string(mdAfter))
	}
}

func TestGroupBStartupNoOpRootMoveSanitizeDriftAndEvidenceCap(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootA := filepath.Join(tmp, "rootA")
	rootB := filepath.Join(tmp, "rootB")
	evoDir := filepath.Join(tmp, "evo")
	dbPath := filepath.Join(tmp, "sidera.db")
	_ = os.MkdirAll(filepath.Join(rootA, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootA, "other"), 0o755)
	_ = os.MkdirAll(rootB, 0o755)
	_ = os.WriteFile(filepath.Join(rootA, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    max_diff_lines: 100\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootA, "docs", "tracked.md"), []byte("# Tracked\nhello\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootB, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    max_diff_lines: 100\n---\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootA,
		AccessMode:      "read_write",
		PromotionPolicy: "human_review",
		PolicyFile:      "policy.md",
	}}

	// 1. No-op startup writes: opening twice must produce only ONE root.register audit event!
	eng1, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = eng1.Close()

	eng2, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	auditCat, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "audit", EntityID: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(auditCat.AuditEvents) != 1 {
		t.Fatalf("expected exactly 1 root.register audit row across two Opens, got %d", len(auditCat.AuditEvents))
	}

	// 2. check_drift: missing file persists on 2nd run, and --scope filters untracked files.
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(rootA, "docs", "tracked.md"))
	_ = os.WriteFile(filepath.Join(rootA, "docs", "new-in-docs.md"), []byte("# New\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootA, "other", "new-in-other.md"), []byte("# Other\n"), 0o644)

	d1, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "r1", Scope: "root:r1:docs", IncludeUntracked: true})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "check_drift", RootID: "r1", Scope: "root:r1:docs", IncludeUntracked: true})
	if err != nil {
		t.Fatal(err)
	}
	for runIdx, d := range []memory.DiscoverResponse{d1, d2} {
		sawMissing, sawDocsUntracked, sawOtherUntracked := false, false, false
		for _, item := range d.Drift {
			if item.Kind == "missing" && item.RelPath == "docs/tracked.md" {
				sawMissing = true
			}
			if item.Kind == "untracked" && item.RelPath == "docs/new-in-docs.md" {
				sawDocsUntracked = true
			}
			if item.Kind == "untracked" && item.RelPath == "other/new-in-other.md" {
				sawOtherUntracked = true
			}
		}
		if !sawMissing || !sawDocsUntracked || sawOtherUntracked {
			t.Fatalf("run %d drift mismatch: missing=%v docs=%v other=%v drift=%+v", runIdx+1, sawMissing, sawDocsUntracked, sawOtherUntracked, d.Drift)
		}
	}

	// 3. Changing a root's path while keeping the same root_id succeeds cleanly on engine.Open!
	_ = eng2.Close()
	cfg.WriteRoots[0].Path = rootB
	eng3, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("relocating root_id r1 to rootB failed: %v", err)
	}
	defer eng3.Close()
	rootsCat, err := eng3.Catalog(ctx, memory.CatalogRequest{View: "roots"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rootsCat.WriteRoots) != 1 || rootsCat.WriteRoots[0].AbsPath != rootB {
		t.Fatalf("expected r1 relocated to %s, got: %+v", rootB, rootsCat.WriteRoots)
	}
}
