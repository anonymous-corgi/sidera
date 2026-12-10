package engine_test

import (
	"context"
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

func TestSectionC109_110_DurableDefaultCurationRoundTripAndClearNoGhosts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(rootDir, "guide.md")
	if err := os.WriteFile(docPath, []byte("# Raw Guide\n\nSome body text.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	makeCfg := func() config.Config {
		cfg := config.Default()
		cfg.Database.Path = filepath.Join(tmp, "memory.db")
		// Intentionally leave cfg.Curation.File EMPTY (#109).
		cfg.Governance.HumanActors = []string{"alice-op"}
		cfg.ScanRoots = []config.RootConfig{{
			ID:         "ws",
			Path:       rootDir,
			AccessMode: "scan_only",
		}}
		return cfg
	}

	eng, err := engine.Open(ctx, makeCfg())
	if err != nil {
		t.Fatal(err)
	}
	wantCurationPath := filepath.Join(tmp, "curation.yaml")
	if eng.CurationFilePath() != wantCurationPath {
		t.Fatalf("#109: expected default curation_file %q, got %q", wantCurationPath, eng.CurationFilePath())
	}

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// #110: Curate Title, Summary, Scope, Role, Tags, Aliases, EnrichedSummary.
	up, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "guide.md",
		Actor:           "guardian-agent",
		Title:           "Curated Guide Title",
		Summary:         "Curated Summary",
		Scope:           "domain:ops",
		Role:            "domain",
		Tags:            []string{"ops", "guide"},
		Aliases:         []string{"运维指南", "ops-handbook"},
		EnrichedSummary: "Crisp enriched summary",
	})
	if err != nil {
		t.Fatalf("curate upsert_target: %v", err)
	}
	if up.Meta["curation_file"] != wantCurationPath {
		t.Fatalf("#109: expected curation_file in Meta, got %+v", up.Meta)
	}
	if _, err := os.Stat(wantCurationPath); err != nil {
		t.Fatalf("#109: expected default curation.yaml to be written at %q: %v", wantCurationPath, err)
	}
	_ = eng.Close()

	// Delete SQLite DB completely and rebuild — all curated fields (incl. Title/Summary/Scope) MUST survive (#109, #110)!
	_ = os.Remove(filepath.Join(tmp, "memory.db"))
	_ = os.Remove(filepath.Join(tmp, "memory.db-wal"))
	_ = os.Remove(filepath.Join(tmp, "memory.db-shm"))

	eng2, err := engine.Open(ctx, makeCfg())
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	cat, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Targets) != 1 {
		t.Fatalf("expected 1 target after rebuild, got %d", len(cat.Targets))
	}
	got := cat.Targets[0]
	if got.Title != "Curated Guide Title" || got.Summary != "Curated Summary" || got.Scope != "domain:ops" || got.Role != "domain" || got.EnrichedSummary != "Crisp enriched summary" || len(got.Aliases) != 2 {
		t.Fatalf("#109/#110: curated fields lost after DB rebuild: %+v", got)
	}

	// #110: Clear fields explicitly — zero ghost values left in SQLite or YAML!
	cleared, err := eng2.Discover(ctx, memory.DiscoverRequest{
		Mode:                 "upsert_target",
		RootID:               "ws",
		RelPath:              "guide.md",
		Actor:                "guardian-agent",
		ClearAliases:         true,
		ClearEnrichedSummary: true,
		ClearTitle:           true,
		ClearScope:           true,
	})
	if err != nil {
		t.Fatalf("clear curation fields: %v", err)
	}
	cTgt := cleared.Targets[0]
	if cTgt.EnrichedSummary != "" || len(cTgt.Aliases) != 0 || cTgt.Title != "Raw Guide" {
		t.Fatalf("#110: ghost curated fields remained after Clear*: %+v", cTgt)
	}

	// #110: Manually removing entry from curation.yaml + presaturate must clear SQLite too!
	if err := os.WriteFile(wantCurationPath, []byte("version: 1\ntargets: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	cat2, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	if cat2.Targets[0].Summary == "Curated Summary" || cat2.Targets[0].Role == "domain" {
		t.Fatalf("#110: removing entry from curation.yaml left stale SQLite state: %+v", cat2.Targets[0])
	}
}

func TestSectionC111_112_DeletedMissingRenameRemoveAndBrokenYAMLResilience(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(rootDir, "old.md")
	newPath := filepath.Join(rootDir, "new.md")
	otherPath := filepath.Join(rootDir, "other.md")
	_ = os.WriteFile(oldPath, []byte("# Old Doc\nBody\n"), 0o644)
	_ = os.WriteFile(otherPath, []byte("# Other Doc\nBody\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Curation.File = filepath.Join(tmp, "curation.yaml")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "old.md",
		Actor:           "guardian-agent",
		EnrichedSummary: "Important curated summary",
		Aliases:         []string{"legacy-alias"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "other.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:old.md",
	}); err != nil {
		t.Fatal(err)
	}

	// Rename old.md -> new.md on disk, then run presaturate: old.md must become missing (#111)!
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	pres, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if pres.Meta["missing_marked"] != 1 {
		t.Fatalf("#111: expected presaturate missing_marked=1, got %+v", pres.Meta)
	}

	// #111: rename_curation migrates old.md -> new.md WITHOUT lstat on deleted old.md,
	// AND rewrites other.md's superseded_by pointer to ws:new.md!
	ren, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:     "rename_curation",
		RootID:   "ws",
		RelPath:  "old.md",
		RenameTo: "new.md",
		Actor:    "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#111 rename_curation failed: %v", err)
	}
	if ren.Meta["rewritten_superseded_by"] != 1 {
		t.Fatalf("#111: expected rewritten_superseded_by=1, got %+v", ren.Meta)
	}
	if len(ren.Targets) != 1 || ren.Targets[0].EnrichedSummary != "Important curated summary" {
		t.Fatalf("#111: expected migrated summary on new.md, got %+v", ren.Targets)
	}

	// #111: remove_curation works cleanly on a deleted file too!
	_ = os.Remove(newPath)
	rem, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:    "remove_curation",
		RootID:  "ws",
		RelPath: "new.md",
		Actor:   "guardian-agent",
	})
	if err != nil {
		t.Fatalf("#111 remove_curation failed on deleted file: %v", err)
	}
	if rem.Meta["existed_in_overlay"] != true {
		t.Fatalf("#111: expected existed_in_overlay=true, got %+v", rem.Meta)
	}

	// #112: Invalid enum values in hand-edited curation.yaml produce invalid_overlay_value anomalies.
	badEnumYAML := `version: 1
targets:
  "ws:other.md":
    role: "superadmin"
    canonical_status: "bogus_status"
    verified_at: "not-a-timestamp"
    authority_weight: 9.5
`
	if err := os.WriteFile(cfg.Curation.File, []byte(badEnumYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	diagEnum, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatalf("#112: diagnose failed on invalid enum values: %v", err)
	}
	invCount := 0
	for _, a := range diagEnum.CurationAnomalies {
		if a.Kind == "invalid_overlay_value" {
			invCount++
		}
	}
	if invCount < 4 {
		t.Fatalf("#112: expected >=4 invalid_overlay_value anomalies, got %d (%+v)", invCount, diagEnum.CurationAnomalies)
	}

	// #111 + #112: Hand-broken YAML syntax in curation.yaml must NOT abort diagnose!
	if err := os.WriteFile(cfg.Curation.File, []byte("version: 1\ntargets:\n  [broken: yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diagBroken, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatalf("#111: diagnose must degrade gracefully on broken curation.yaml, got err=%v", err)
	}
	foundYAMLAnom := false
	for _, a := range diagBroken.CurationAnomalies {
		if a.Kind == "invalid_overlay_yaml" {
			foundYAMLAnom = true
		}
	}
	if !foundYAMLAnom {
		t.Fatalf("#111/#112: expected invalid_overlay_yaml anomaly, got %+v", diagBroken.CurationAnomalies)
	}
	if secErrs, _ := diagBroken.Meta["section_errors"].(map[string]string); len(secErrs) == 0 {
		t.Fatalf("#111: expected section_errors in diagnose Meta, got %+v", diagBroken.Meta)
	}
}

func TestSectionC113_114_115_LinksBoundariesAuthCyclesStandaloneAndSelfExclusion(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	// #115: Put curation.yaml INSIDE rootDir to verify self-exclusion from presaturate & drift!
	insideCuration := filepath.Join(rootDir, "curation.yaml")
	_ = os.WriteFile(insideCuration, []byte("version: 1\ntargets: {}\n"), 0o644)

	// #115 link boundary: plan.md vs backup-plan.md + referrer mentioning ONLY backup-plan.md.
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "plan.md"), []byte("# Core Plan\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "backup-plan.md"), []byte("# Backup Plan\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "overview.md"), []byte("# Overview\nSee backup-plan.md for failover.\n"), 0o644)

	// #115 standalone suffixes (distinct stems, no family): must remain "active", NOT "draft" or "canonical"!
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "lonely-archive.md"), []byte("# Lonely Archive\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "orphan-draft.md"), []byte("# Orphan Draft\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "unique-master.md"), []byte("# Unique Master\n"), 0o644)

	// Multi-member version family for #114c (verified_at/aliases alone must NOT silence version_conflicts!).
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "spec-v1.md"), []byte("# Spec V1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "spec-v2.md"), []byte("# Spec V2\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Curation.File = insideCuration
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	cat, err := eng.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]memory.TargetSummary{}
	for _, tgt := range cat.Targets {
		if strings.HasSuffix(tgt.RelPath, "curation.yaml") {
			t.Fatalf("#115: curation.yaml inside root was indexed as a target!")
		}
		byKey[tgt.TargetKey] = tgt
	}

	// #115 link boundary: backup-plan.md has inlink=1 from overview.md; plan.md MUST have inlink=0!
	if byKey["ws:docs/backup-plan.md"].InlinkCount != 1 {
		t.Fatalf("#115: expected backup-plan.md InlinkCount=1, got %d", byKey["ws:docs/backup-plan.md"].InlinkCount)
	}
	if byKey["ws:docs/plan.md"].InlinkCount != 0 {
		t.Fatalf("#115: plan.md false-matched inside backup-plan.md! InlinkCount=%d", byKey["ws:docs/plan.md"].InlinkCount)
	}

	// #115 standalone suffixes stay "active".
	for _, k := range []string{"ws:docs/lonely-archive.md", "ws:docs/orphan-draft.md", "ws:docs/unique-master.md"} {
		if byKey[k].CanonicalStatus != "active" {
			t.Fatalf("#115: standalone %s got canonical_status=%q, want active", k, byKey[k].CanonicalStatus)
		}
	}

	// #237 (Decision 9): default actor "cli" cannot send signal="verified", while named workers CAN.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "cli",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ws:docs/spec-v1.md",
			Signal:    "verified",
		},
	}); err == nil {
		t.Fatalf("#237: expected default actor 'cli' feedback signal=verified to be refused")
	}

	// #114a & #114c: curating verified_at ONLY must NOT stamp enriched_hash AND must NOT silence version_conflicts!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "guardian-agent",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ws:docs/spec-v1.md",
			Signal:    "verified",
		},
	}); err != nil {
		t.Fatalf("guardian verified feedback: %v", err)
	}
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "guardian-agent",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ws:docs/spec-v2.md",
			Signal:    "verified",
		},
	}); err != nil {
		t.Fatalf("guardian verified feedback v2: %v", err)
	}
	diag114, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	foundSpecConflict := false
	for _, vc := range diag114.VersionConflicts {
		if strings.Contains(vc.FamilyKey, "spec.md") {
			foundSpecConflict = true
		}
	}
	if !foundSpecConflict {
		t.Fatalf("#114c: verified_at alone wrongly silenced version_conflicts for spec family!")
	}
	// Curating canonical_status ONLY on plan.md must NOT stamp enriched_hash (still unenriched)!
	upPlan, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "docs/plan.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "canonical",
	})
	if err != nil {
		t.Fatal(err)
	}
	if upPlan.Targets[0].EnrichedHash != "" {
		t.Fatalf("#114a: canonical_status alone stamped enriched_hash=%q", upPlan.Targets[0].EnrichedHash)
	}

	// #115: superseded_by auto-sets canonical_status=superseded, rejects self-ref and cycles!
	upSup, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/spec-v1.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/spec-v2.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	if upSup.Targets[0].CanonicalStatus != "superseded" {
		t.Fatalf("#115: expected superseded_by to auto-set canonical_status=superseded, got %q", upSup.Targets[0].CanonicalStatus)
	}
	// Self-reference rejected.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/spec-v2.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/spec-v2.md",
	}); err == nil {
		t.Fatalf("#115: expected self-referential superseded_by to be rejected")
	}
	// 2-node cycle rejected (spec-v2 -> spec-v1 while spec-v1 -> spec-v2).
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/spec-v2.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/spec-v1.md",
	}); err == nil {
		t.Fatalf("#115: expected superseded_by cycle to be rejected")
	}
	// Contradiction canonical_status=canonical + superseded_by rejected.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "docs/plan.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "canonical",
		SupersededBy:    "ws:docs/backup-plan.md",
	}); err == nil {
		t.Fatalf("#115: expected canonical + superseded_by contradiction to be rejected")
	}
}

func TestSectionC113_LinearLinkExtractionPerformance(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "scale")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create 400 docs referencing neighbors — would take many seconds under O(N^2),
	// should finish well under 2s linearly.
	for i := 0; i < 400; i++ {
		next := (i + 1) % 400
		body := fmt.Sprintf("# Doc %03d\n\nReferences doc-%03d.md and extra text %s.\n", i, next, strings.Repeat("alpha beta gamma ", 20))
		if err := os.WriteFile(filepath.Join(rootDir, fmt.Sprintf("doc-%03d.md", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "sc", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	start := time.Now()
	resp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.IndexedCount != 400 {
		t.Fatalf("expected 400 indexed, got %d", resp.IndexedCount)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("#113: linear presaturate on 400 docs took too long: %v", elapsed)
	}

	// Single-target upsert must be super fast (incremental, not re-scanning all 400 files).
	tUp := time.Now()
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "sc",
		RelPath:         "doc-000.md",
		Actor:           "guardian-agent",
		EnrichedSummary: "Incremental test",
	}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(tUp); elapsed > 2*time.Second {
		t.Fatalf("#113: incremental single-target upsert took too long: %v", elapsed)
	}
}
