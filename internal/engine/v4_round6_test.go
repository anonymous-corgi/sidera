package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound6_162_NoOverlayAllowsOrdinaryFileEditsAndConfigRoleChanges(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wsDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "refs"), 0o755)

	docPath := filepath.Join(wsDir, "docs", "router.md")
	refPath := filepath.Join(wsDir, "refs", "guide.md")
	_ = os.WriteFile(docPath, []byte("# Router handbook\nHow to reboot the router.\n"), 0o644)
	_ = os.WriteFile(refPath, []byte("# Reference Guide\nStatic reference details.\n"), 0o644)

	dbPath := filepath.Join(tmp, "db", "memory.db")
	curPath := filepath.Join(tmp, "db", "curation.yaml")

	cfg1 := config.Default()
	cfg1.Database.Path = dbPath
	cfg1.ScanRoots = []config.RootConfig{{
		ID:          "ws",
		Path:        wsDir,
		AccessMode:  "scan_only",
		DefaultRole: "knowledge",
	}}
	eng1, err := engine.Open(ctx, cfg1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(curPath); !os.IsNotExist(statErr) {
		t.Fatalf("#162: expected no curation.yaml after initial crawl of uncurated files")
	}

	// Repro 1: edit title & summary of an uncurated file while no curation.yaml exists.
	_ = os.WriteFile(docPath, []byte("# Router handbook v2\nReboot from the admin page instead.\n"), 0o644)
	pres1, err := eng1.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if pres1.Meta["curation_exported"] != nil {
		t.Fatalf("#162 repro 1: ordinary file edit must NOT trigger curation export, got meta=%+v", pres1.Meta)
	}
	if _, statErr := os.Stat(curPath); !os.IsNotExist(statErr) {
		t.Fatalf("#162 repro 1: ordinary file edit must NOT create curation.yaml")
	}
	cat1, err := eng1.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	var gotDoc *memory.TargetSummary
	for i := range cat1.Targets {
		if cat1.Targets[i].RelPath == "docs/router.md" {
			gotDoc = &cat1.Targets[i]
		}
	}
	if gotDoc == nil || gotDoc.Title != "Router handbook v2" || !strings.Contains(gotDoc.Summary, "admin page") {
		t.Fatalf("#162 repro 1: expected fresh title/summary after file edit, got %+v", gotDoc)
	}
	_ = eng1.Close()

	// Repro 2: change default_role and add role_rules while no curation.yaml exists.
	cfg2 := config.Default()
	cfg2.Database.Path = dbPath
	cfg2.ScanRoots = []config.RootConfig{{
		ID:          "ws",
		Path:        wsDir,
		AccessMode:  "scan_only",
		DefaultRole: "reference",
		RoleRules: []config.RoleRuleConfig{
			{Glob: "docs/**", Role: "domain"},
		},
	}}
	eng2, err := engine.Open(ctx, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()

	pres2, err := eng2.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	if pres2.Meta["curation_exported"] != nil {
		t.Fatalf("#162 repro 2: config role change must NOT trigger curation export, got meta=%+v", pres2.Meta)
	}
	if _, statErr := os.Stat(curPath); !os.IsNotExist(statErr) {
		t.Fatalf("#162 repro 2: config role change must NOT create curation.yaml")
	}
	cat2, err := eng2.Catalog(ctx, memory.CatalogRequest{View: "targets"})
	if err != nil {
		t.Fatal(err)
	}
	rolesByPath := map[string]string{}
	for _, tgt := range cat2.Targets {
		rolesByPath[tgt.RelPath] = tgt.Role
	}
	if rolesByPath["docs/router.md"] != "domain" || rolesByPath["refs/guide.md"] != "reference" {
		t.Fatalf("#162 repro 2: expected new role_rules & default_role applied, got roles=%+v", rolesByPath)
	}
}

func TestRound6_165a_DualOverlayWarningNamesBothPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dbDir := filepath.Join(tmp, "db")
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dbDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "a.md"), []byte("# A\n"), 0o644)

	cfgCur := filepath.Join(cfgDir, "curation.yaml")
	dbCur := filepath.Join(dbDir, "curation.yaml")
	_ = os.WriteFile(cfgCur, []byte("version: 1\ntargets: {}\n"), 0o644)
	_ = os.WriteFile(dbCur, []byte("version: 1\ntargets: {}\n"), 0o644)

	cfg := config.Default()
	cfg.LoadedFrom = filepath.Join(cfgDir, "memory.yaml")
	cfg.Database.Path = filepath.Join(dbDir, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Both ConfigWarnings (doctor/mcp/diagnose) and discover warnings must name BOTH overlay paths!
	cw := eng.ConfigWarnings(ctx)
	foundCW := false
	for _, w := range cw {
		if strings.Contains(w, cfgCur) && strings.Contains(w, dbCur) {
			foundCW = true
		}
	}
	if !foundCW {
		t.Fatalf("#165a: expected ConfigWarnings to name both %q and %q, got %v", cfgCur, dbCur, cw)
	}

	pres, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})
	if err != nil {
		t.Fatal(err)
	}
	warns, _ := pres.Meta["warnings"].([]string)
	foundDW := false
	for _, w := range warns {
		if strings.Contains(w, cfgCur) && strings.Contains(w, dbCur) {
			foundDW = true
		}
	}
	if !foundDW {
		t.Fatalf("#165a: expected discover warnings to name both %q and %q, got %v", cfgCur, dbCur, warns)
	}
}

func TestRound6_164_AbsoluteRootPrefixedAndDotSlashPathRecall(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	spaceDir := filepath.Join(tmp, "space")
	_ = os.MkdirAll(filepath.Join(spaceDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(spaceDir, "roles", "oncall"), 0o755)
	_ = os.MkdirAll(filepath.Join(spaceDir, "roles", "release"), 0o755)

	deployAbs := filepath.Join(spaceDir, "docs", "deploy.md")
	deployV2Abs := filepath.Join(spaceDir, "docs", "deploy-v2.md")
	rootUniqueAbs := filepath.Join(spaceDir, "handbook.md")
	oncallAbs := filepath.Join(spaceDir, "roles", "oncall", "ROLE.md")
	_ = os.WriteFile(deployAbs, []byte("# Deploy V1\nLegacy deployment checklist.\n"), 0o644)
	_ = os.WriteFile(deployV2Abs, []byte("# Deploy V2\nCurrent deployment checklist.\n"), 0o644)
	_ = os.WriteFile(rootUniqueAbs, []byte("# Operator Handbook\nRunbook notes for operations.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "memory.yaml"), []byte("version: 1\n# references "+rootUniqueAbs+"\n"), 0o644)
	_ = os.WriteFile(oncallAbs, []byte("# Oncall Role\nOncall triage duties.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "roles", "release", "ROLE.md"), []byte("# Release Role\nRelease duties.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "space", Path: spaceDir, AccessMode: "scan_only", DefaultRole: "knowledge"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	// Curate docs/deploy.md as superseded by docs/deploy-v2.md (#164 repro).
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "space", RelPath: "docs/deploy.md",
		Actor: "guardian-agent", CanonicalStatus: "superseded", SupersededBy: "space:docs/deploy-v2.md",
	}); err != nil {
		t.Fatal(err)
	}

	// All 4 path forms must recognize superseded docs/deploy.md and return it Top-1!
	for _, q := range []string{
		"docs/deploy.md",
		deployAbs,
		"space/docs/deploy.md",
		"./docs/deploy.md",
	} {
		r, err := eng.Recall(ctx, memory.RecallRequest{Query: q, Limit: 5, SkipTelemetry: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Targets) == 0 || r.Targets[0].RelPath != "docs/deploy.md" {
			t.Fatalf("#164: query %q expected docs/deploy.md Top-1, got %+v", q, r.Targets)
		}
	}

	// Root-level active doc queried by absolute path, root-prefixed path, and ./ path must be Top-1!
	for _, q := range []string{
		rootUniqueAbs,
		"space/handbook.md",
		"./handbook.md",
	} {
		r, err := eng.Recall(ctx, memory.RecallRequest{Query: q, Limit: 5, SkipTelemetry: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Targets) == 0 || r.Targets[0].RelPath != "handbook.md" {
			t.Fatalf("#164: query %q expected handbook.md Top-1, got %+v", q, r.Targets)
		}
	}

	// Colliding ROLE.md queried by absolute path must still return ONLY roles/oncall/ROLE.md Top-1!
	rRole, err := eng.Recall(ctx, memory.RecallRequest{Query: oncallAbs, Limit: 5, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rRole.Targets) == 0 || rRole.Targets[0].RelPath != "roles/oncall/ROLE.md" {
		t.Fatalf("#164/#156: absolute path %q expected roles/oncall/ROLE.md Top-1, got %+v", oncallAbs, rRole.Targets)
	}
}

func TestRound7_167_MultiRootAbsoluteNestedAndURLPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	spaceDir := filepath.Join(tmp, "space")
	otherDir := filepath.Join(tmp, "other")
	_ = os.MkdirAll(filepath.Join(spaceDir, "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(spaceDir, "archive", "docs"), 0o755)
	_ = os.MkdirAll(filepath.Join(otherDir, "docs"), 0o755)

	_ = os.WriteFile(filepath.Join(spaceDir, "docs", "deploy.md"), []byte("# Space Deploy V1\nLegacy deployment checklist.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "docs", "deploy-v2.md"), []byte("# Space Deploy V2\nCurrent deployment checklist.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(spaceDir, "archive", "docs", "deploy.md"), []byte("# Archive Deploy\nHistorical release procedure.\n"), 0o644)
	otherDeployAbs := filepath.Join(otherDir, "docs", "deploy.md")
	_ = os.WriteFile(otherDeployAbs, []byte("# Other Deploy\nIndependent service deployment guide.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{
		{ID: "space", Path: spaceDir, AccessMode: "scan_only", DefaultRole: "knowledge"},
		{ID: "other", Path: otherDir, AccessMode: "scan_only", DefaultRole: "knowledge"},
	}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}
	// Curate space:docs/deploy.md as superseded by space:docs/deploy-v2.md.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode: "upsert_target", RootID: "space", RelPath: "docs/deploy.md",
		Actor: "guardian-agent", CanonicalStatus: "superseded", SupersededBy: "space:docs/deploy-v2.md",
	}); err != nil {
		t.Fatal(err)
	}

	// Repro 1: exact absolute path of other:docs/deploy.md returns ONLY other:docs/deploy.md
	// at exact-file boost; retired space:docs/deploy.md must stay hidden!
	rAbs, err := eng.Recall(ctx, memory.RecallRequest{Query: otherDeployAbs, Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rAbs.Targets) == 0 || rAbs.Targets[0].TargetKey != "other:docs/deploy.md" {
		t.Fatalf("#167 repro 1: expected other:docs/deploy.md Top-1, got %+v", rAbs.Targets)
	}
	for _, tgt := range rAbs.Targets {
		if tgt.TargetKey == "space:docs/deploy.md" {
			t.Fatalf("#167 repro 1: retired space:docs/deploy.md leaked into abs-path recall for other root: %+v", rAbs.Targets)
		}
	}

	// Repro 2: exact relative path "archive/docs/deploy.md" returns space:archive/docs/deploy.md Top-1
	// alone at exact-file relevance (>=2.0), NOT other:docs/deploy.md or retired space:docs/deploy.md!
	rNested, err := eng.Recall(ctx, memory.RecallRequest{Query: "archive/docs/deploy.md", Limit: 8, Explain: true, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rNested.Targets) == 0 || rNested.Targets[0].TargetKey != "space:archive/docs/deploy.md" {
		t.Fatalf("#167 repro 2: expected space:archive/docs/deploy.md Top-1, got %+v", rNested.Targets)
	}
	for _, tgt := range rNested.Targets {
		if tgt.TargetKey == "space:docs/deploy.md" {
			t.Fatalf("#167 repro 2: retired space:docs/deploy.md should stay hidden for 'archive/docs/deploy.md': %+v", rNested.Targets)
		}
		if tgt.TargetKey == "other:docs/deploy.md" && tgt.ScoreBreakdown != nil && tgt.ScoreBreakdown.Relevance >= 2.0 {
			t.Fatalf("#167 repro 2: other:docs/deploy.md falsely got exact-file boost %.2f for 'archive/docs/deploy.md'", tgt.ScoreBreakdown.Relevance)
		}
	}

	// Repro 3: path from another checkout or URL ending in /docs/deploy.md must NOT give
	// exact-file boost (>=2.0) or unhide superseded space:docs/deploy.md!
	for _, q := range []string{
		"/external/checkout/docs/deploy.md",
		"https://example.com/repo/docs/deploy.md",
	} {
		rExt, err := eng.Recall(ctx, memory.RecallRequest{Query: q, Limit: 8, Explain: true, SkipTelemetry: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, tgt := range rExt.Targets {
			if tgt.TargetKey == "space:docs/deploy.md" {
				t.Fatalf("#167 repro 3: retired space:docs/deploy.md leaked for %q: %+v", q, rExt.Targets)
			}
			if tgt.ScoreBreakdown != nil && tgt.ScoreBreakdown.Relevance >= 2.0 {
				t.Fatalf("#167 repro 3: %s falsely got exact-file boost %.2f for %q", tgt.TargetKey, tgt.ScoreBreakdown.Relevance, q)
			}
		}
	}
}
