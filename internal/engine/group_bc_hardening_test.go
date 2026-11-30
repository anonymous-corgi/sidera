package engine_test

import (
	"context"
	"database/sql"
	"fmt"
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

	// 3. Policy YAML typos and invalid values rejected.
	badPolicies := map[string]string{
		"unknown top-level key": "---\npath_rule:\n  - glob: \"**/CONSTITUTION.md\"\n---\n",
		"unknown path_rule key": "---\nrisk_classes:\n  ok:\n    quorum: 1\npath_rules:\n  - glob: \"**/CONSTITUTION.md\"\n    protect: true\n---\n",
		"zero quorum non-human": "---\nrisk_classes:\n  broken:\n    require_verified: 1\n---\n",
		"unknown path risk_class": "---\nrisk_classes:\n  pitfall:\n    quorum: 2\npath_rules:\n  - glob: \"**/ROLE.md\"\n    risk_class: nonexistent\n---\n",
		"invalid glob pattern": "---\nrisk_classes:\n  pitfall:\n    quorum: 2\npath_rules:\n  - glob: \"[unclosed\"\n    risk_class: pitfall\n---\n",
	}
	for name, body := range badPolicies {
		pFile := filepath.Join(tmp, strings.ReplaceAll(name, " ", "_")+".md")
		_ = os.WriteFile(pFile, []byte(body), 0o644)
		if _, err := engine.LoadQuorumPolicy(tmp, filepath.Base(pFile)); err == nil {
			t.Fatalf("expected LoadQuorumPolicy to reject %q", name)
		}
	}
}

func TestGroupBRuleComponentWiseMergeAndGroupCKnobs(t *testing.T) {
	tmp := t.TempDir()
	policyMD := `---
rolling_window_days: 30
objection_timeout_days: 14
max_diff_lines_default: 200
risk_classes:
  fact_fix:
    quorum: 1
    require_verified: 0
  skill:
    quorum: 3
    require_verified: 1
    max_diff_lines: 50
  role:
    quorum: 2
    require_verified: 2
    cooldown_days: 60
    max_diff_lines: 3
    max_added_lines: 2
    max_removed_lines: 1
    min_distinct_task_types: 2
  delete:
    quorum: 4
    require_verified: 1
path_rules:
  - glob: "./**/ROLE.md"
    risk_class: role
---
# Policy
`
	_ = os.WriteFile(filepath.Join(tmp, "policy.md"), []byte(policyMD), 0o644)
	pol, err := engine.LoadQuorumPolicy(tmp, "policy.md")
	if err != nil {
		t.Fatalf("LoadQuorumPolicy: %v", err)
	}

	// 1. Component-wise merge: skill (quorum=3, max_diff=50) + role path_rule
	//    (quorum=2, req_ver=2, cooldown=60, max_diff=3, max_added=2, max_removed=1, min_task_types=2).
	rule, err := pol.ResolveRuleForChange("agents/a/ROLE.md", "skill", "modify")
	if err != nil {
		t.Fatalf("ResolveRuleForChange: %v", err)
	}
	if rule.Quorum != 3 || rule.RequireVerified != 2 || rule.CooldownDays != 60 ||
		rule.MaxDiffLines != 3 || rule.MaxAddedLines != 2 || rule.MaxRemovedLines != 1 ||
		rule.MinDistinctTaskTypes != 2 {
		t.Fatalf("component-wise merge failed: got %+v", rule)
	}

	// 2. Group C #18: delete change_kind floor elevates mislabelled fact_fix -> quorum=4, req_ver=1!
	delRule, err := pol.ResolveRuleForChange("skills/old.md", "fact_fix", "delete")
	if err != nil {
		t.Fatalf("ResolveRuleForChange delete floor: %v", err)
	}
	if delRule.Quorum != 4 || delRule.RequireVerified != 1 {
		t.Fatalf("expected delete floor (quorum=4, req_ver=1), got %+v", delRule)
	}

	// 3. Group C #19 end-to-end in curator: max_added_lines, max_removed_lines, min_distinct_task_types.
	ctx := context.Background()
	rootDir := filepath.Join(tmp, "root")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte(policyMD), 0o644)
	origRole := "# Role\n- keep\n- old1\n- old2\n"
	_ = os.WriteFile(filepath.Join(rootDir, "ROLE.md"), []byte(origRole), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "quorum",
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

	// 3b. Valid 1-line addition to ROLE.md checks min_distinct_task_types=2.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-task-types",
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
	// Two verified sessions with the SAME task_type ("review") -> not_yet (distinct_task_types=1/2).
	for i := 1; i <= 2; i++ {
		if _, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode: "evidence",
			Evidence: &memory.EvidenceInput{
				ProposalID: "P-task-types",
				Kind:       "verified",
				PatchRev:   1,
				RootConvID: fmt.Sprintf("c%d", i),
				TaskID:     fmt.Sprintf("t%d", i),
				TaskType:   "review",
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	r1, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]memory.CuratorOutcome)
	for _, o := range r1.Outcomes {
		byID[o.ProposalID] = o
	}
	if byID["P-too-many-removals"].Status != "lint_failed" || !strings.Contains(strings.Join(byID["P-too-many-removals"].LintIssues, ","), "max_removed_lines") {
		t.Fatalf("expected max_removed_lines lint failure, got: %+v", byID["P-too-many-removals"])
	}
	if byID["P-task-types"].Status != "not_yet" || !strings.Contains(byID["P-task-types"].Reason, "distinct_task_types=1/2") {
		t.Fatalf("expected not_yet due to distinct_task_types=1/2, got: %+v", byID["P-task-types"])
	}

	// Add a 3rd session with a 2nd distinct task_type ("debugging") -> would_apply!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID: "P-task-types",
			Kind:       "hit",
			PatchRev:   1,
			RootConvID: "c3",
			TaskID:     "t3",
			TaskType:   "debugging",
		},
	}); err != nil {
		t.Fatal(err)
	}
	r2, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range r2.Outcomes {
		if o.ProposalID == "P-task-types" && o.Status != "would_apply" {
			t.Fatalf("expected would_apply once 2 distinct task types exist, got: %+v", o)
		}
	}
}

func TestGroupBEvidencePatchRevMigrationAndReverify(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "v2.db")
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    quorum: 1\n    require_verified: 1\n---\n"), 0o644)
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
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootDir,
		AccessMode:      "read_write",
		PromotionPolicy: "quorum",
		PolicyFile:      "policy.md",
	}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open upgraded v3 db: %v", err)
	}
	defer eng.Close()

	cur := time.Date(2026, 11, 29, 10, 10, 0, 0, time.UTC)
	eng.SetClock(func() time.Time { return cur })

	// Same session records failed on rev 1.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID: "P-mig", Kind: "failed", PatchRev: 1, RootConvID: "c1", TaskID: "t1",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// SUPERSEDE to rev 2.
	cur = cur.Add(time.Minute)
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			Decision:         "SUPERSEDE",
			TargetProposalID: "P-mig",
			Patch:            "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-- a\n+- c\n",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// SAME session (c1, t1) re-verifies on rev 2 -> MUST succeed (NOT duplicate)!
	cur = cur.Add(time.Minute)
	ev2, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{
			ProposalID: "P-mig", Kind: "verified", PatchRev: 2, RootConvID: "c1", TaskID: "t1",
		},
	})
	if err != nil || ev2.Status != "applied" || !strings.HasSuffix(ev2.EvidenceFile, "c1--t1--rev2--verified.md") {
		t.Fatalf("expected rev2 re-verify to succeed with rev2 filename, got err=%v resp=%+v", err, ev2)
	}

	// Curator folds verified(rev1) -> failed(rev1) -> verified(rev2) => would_apply!
	res, err := eng.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true, SkipSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Status != "would_apply" || res.Outcomes[0].VerifiedCurrentRev != 1 {
		t.Fatalf("expected would_apply after rev2 re-verify, got: %+v", res.Outcomes)
	}
}

func TestGroupBMalformedMarkdownIsolationAndDiscussionRoundTrip(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "root")
	evoDir := filepath.Join(tmp, "evo")
	_ = os.MkdirAll(rootDir, 0o755)
	_ = os.MkdirAll(filepath.Join(evoDir, "proposals"), 0o755)
	_ = os.MkdirAll(filepath.Join(evoDir, "evidence", "P-good"), 0o755)

	// 1. Write 1 malformed proposal (invalid kind + broken yaml), 1 valid proposal with uppercase Status & Discussion note, 1 bad evidence.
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
	_ = os.WriteFile(filepath.Join(evoDir, "evidence", "P-good", "bad.md"), []byte("---\nproposal_id: P-good\nkind: bogus\nroot_conv_id: c1\ntask_id: t1\n---\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "sidera.db")
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{ID: "r1", Path: rootDir, AccessMode: "read_write", PromotionPolicy: "quorum"}}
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
	if len(warns) < 3 {
		t.Fatalf("expected >=3 warnings for malformed files, got: %+v", syncResp.Meta)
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
	_ = os.WriteFile(filepath.Join(rootA, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    quorum: 1\n    require_verified: 0\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootA, "docs", "tracked.md"), []byte("# Tracked\nhello\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootB, "policy.md"), []byte("---\nrisk_classes:\n  fact_fix:\n    quorum: 1\n    require_verified: 0\n---\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.ProposalStore.Dir = evoDir
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "r1",
		Path:            rootA,
		AccessMode:      "read_write",
		PromotionPolicy: "quorum",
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

	// 3. sanitizeFilePart collision resistance: cl/456 vs cl_456 and >80-char shared prefix.
	orig := "# Doc\n- a\n"
	_ = os.WriteFile(filepath.Join(rootA, "doc.md"), []byte(orig), 0o644)
	if _, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "propose",
		Proposal: &memory.ProposalDraft{
			ProposalID: "P-col",
			ChangeKind: "modify",
			RiskClass:  "fact_fix",
			Scope:      "docs",
			TargetRef:  "r1:doc.md",
			BaseSHA:    shaHex(orig),
			Summary:    "collision & >500 evidence test",
			Patch:      "--- a/doc.md\n+++ b/doc.md\n@@ -1,2 +1,2 @@\n # Doc\n-- a\n+- b\n",
		},
	}); err != nil {
		t.Fatal(err)
	}
	evSlash, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{ProposalID: "P-col", Kind: "hit", PatchRev: 1, RootConvID: "c1", TaskID: "cl/456"},
	})
	if err != nil {
		t.Fatal(err)
	}
	evUnder, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{ProposalID: "P-col", Kind: "hit", PatchRev: 1, RootConvID: "c1", TaskID: "cl_456"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evSlash.EvidenceFile == evUnder.EvidenceFile {
		t.Fatalf("cl/456 and cl_456 collided on disk: %s", evSlash.EvidenceFile)
	}
	longPrefix := strings.Repeat("a", 85)
	evLong1, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{ProposalID: "P-col", Kind: "hit", PatchRev: 1, RootConvID: "c1", TaskID: longPrefix + "-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	evLong2, err := eng2.Reflect(ctx, memory.ReflectRequest{
		Mode: "evidence",
		Evidence: &memory.EvidenceInput{ProposalID: "P-col", Kind: "hit", PatchRev: 1, RootConvID: "c1", TaskID: longPrefix + "-2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evLong1.EvidenceFile == evLong2.EvidenceFile {
		t.Fatalf(">80-char shared-prefix task IDs collided: %s", evLong1.EvidenceFile)
	}

	// 4. listProposalEvidence > 500 rows: curator MUST see row #510 (objection) and Catalog(limit=5) returns newest rows!
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	baseT := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	tx, _ := rawDB.Begin()
	for i := 0; i < 505; i++ {
		_, err := tx.Exec(`
			INSERT INTO proposal_evidence (evidence_id, proposal_id, kind, patch_rev, root_conv_id, task_id, created_at)
			VALUES (?, 'P-col', 'hit', 1, ?, ?, ?)`,
			fmt.Sprintf("evi_bulk_%04d", i), fmt.Sprintf("bulk_%04d", i), "t", baseT.Add(time.Duration(i)*time.Second).Format(time.RFC3339),
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Row #506+ is the crucial objection with the newest timestamp!
	objTime := baseT.Add(1000 * time.Second).Format(time.RFC3339)
	if _, err := tx.Exec(`
		INSERT INTO proposal_evidence (evidence_id, proposal_id, kind, patch_rev, root_conv_id, task_id, objection_type, created_at)
		VALUES ('evi_obj_last', 'P-col', 'objection', 1, 'conv_last', 'task_last', 'wrong', ?)`, objTime); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	eng2.SetClock(func() time.Time { return baseT.Add(1100 * time.Second) })
	cur500, err := eng2.Resolve(ctx, memory.ResolveRequest{Mode: "settle_quorum", DryRun: true, SkipSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(cur500.Outcomes) != 1 || cur500.Outcomes[0].Status != "contested" {
		t.Fatalf("expected curator to see objection past 500 rows (contested), got: %+v", cur500.Outcomes)
	}
	evTop, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "evidence", EntityID: "P-col", Limit: 5})
	if err != nil || len(evTop.Evidence) != 5 {
		t.Fatalf("catalog evidence limit=5 failed: err=%v len=%d", err, len(evTop.Evidence))
	}
	sawLastObj := false
	for _, ev := range evTop.Evidence {
		if ev.EvidenceID == "evi_obj_last" {
			sawLastObj = true
		}
	}
	if !sawLastObj {
		t.Fatalf("expected Catalog(evidence, limit=5) to include newest objection row, got: %+v", evTop.Evidence)
	}
	_ = eng2.Close()

	// 5. Changing a root's path while keeping the same root_id succeeds cleanly on engine.Open!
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
