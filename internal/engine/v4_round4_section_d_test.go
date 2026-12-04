package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

func TestRound4_144_ContextAwareSupersededHidingDanglingCheckAndWarn(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "old-checklist.md"), []byte("# Old Checklist\nLegacy checklist for deploy preflight.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "new-guide.md"), []byte("# New Guide\nModern deploy guide for production.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})

	// #144: Curating --superseded-by pointing to nonexistent target MUST emit warning in Meta.
	warnResp, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/old-checklist.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/nonexistent.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	if warnResp.Meta["warning"] == nil {
		t.Fatalf("#144: expected warning when superseded_by names no indexed target, got Meta=%+v", warnResp.Meta)
	}

	// Point superseded_by to real new-guide.md.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/old-checklist.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/new-guide.md",
	}); err != nil {
		t.Fatal(err)
	}

	// Query "deploy": successor new-guide.md IS in results -> old-checklist.md hidden by default.
	rDeploy, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "deploy",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range rDeploy.Targets {
		if tgt.TargetKey == "ws:docs/old-checklist.md" {
			t.Fatalf("#144: superseded old-checklist.md should stay hidden when live successor is in result set")
		}
	}

	// Query "checklist": successor new-guide.md does NOT match -> old-checklist.md MUST return
	// with ×0.25 demotion and superseded_by intact (not silently vanish!).
	rCheck, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "checklist",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rCheck.Targets) != 1 || rCheck.Targets[0].TargetKey != "ws:docs/old-checklist.md" {
		t.Fatalf("#144: expected old-checklist.md fallback when successor absent, got %+v", rCheck.Targets)
	}
	if rCheck.Targets[0].SupersededBy != "ws:docs/new-guide.md" || rCheck.Targets[0].ScoreBreakdown.DemotionMult > 0.30 {
		t.Fatalf("#144: expected demotion=0.25 and superseded_by intact, got %+v", rCheck.Targets[0])
	}

	// Archive the successor new-guide.md -> old-checklist.md MUST return on "deploy" AND
	// diagnose MUST flag dangling_superseded_by!
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "docs/new-guide.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "archived",
	})
	rAfterArch, _ := eng.Recall(ctx, memory.RecallRequest{
		Query:         "deploy",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if len(rAfterArch.Targets) == 0 || rAfterArch.Targets[0].TargetKey != "ws:docs/old-checklist.md" {
		t.Fatalf("#144: when successor is archived, old-checklist.md should return instead of empty results, got %+v", rAfterArch.Targets)
	}
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "diagnose",
		Tasks: []string{"curation_anomalies"},
	})
	if err != nil {
		t.Fatal(err)
	}
	foundDangling := false
	for _, a := range diag.CurationAnomalies {
		if a.Kind == "dangling_superseded_by" && a.TargetKey == "ws:docs/old-checklist.md" {
			foundDangling = true
		}
	}
	if !foundDangling {
		t.Fatalf("#144: expected dangling_superseded_by for archived successor, got %+v", diag.CurationAnomalies)
	}
}

func TestRound4_145_SnakeCaseCoverageMatch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "sqlite-config.md"), []byte("# SQLite Config\nSet busy_timeout to 5000 ms for concurrent writers.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "prose.md"), []byte("# Prose Notes\nWhen a busy worker hits a timeout, retry with backoff.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})

	// Query "busy timeout" against "Set busy_timeout to 5000" MUST yield coverage == 1.0!
	rec, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "busy timeout",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tgt := range rec.Targets {
		if tgt.TargetKey == "ws:docs/sqlite-config.md" {
			found = true
			if tgt.ScoreBreakdown == nil || tgt.ScoreBreakdown.Coverage < 0.99 {
				t.Fatalf("#145: expected coverage=1.0 for snake_case busy_timeout, got %+v", tgt.ScoreBreakdown)
			}
		}
	}
	if !found {
		t.Fatalf("#145: sqlite-config.md not found in recall results: %+v", rec.Targets)
	}

	// Query "busy_timeout" MUST rank exact-identifier sqlite-config.md Top-1!
	recExact, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "busy_timeout",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recExact.Targets) == 0 || recExact.Targets[0].TargetKey != "ws:docs/sqlite-config.md" {
		t.Fatalf("#145: expected sqlite-config.md Top-1 for 'busy_timeout', got %+v", recExact.Targets)
	}
}

func TestRound4_146_SubassetsOfArchivedAndSupersededSkills(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "skills/legacy-deploy/references"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootDir, "skills/active-deploy"), 0o755)

	_ = os.WriteFile(filepath.Join(rootDir, "skills/legacy-deploy/SKILL.md"), []byte("---\nrole: skill\n---\n# Legacy Deploy\nOld deployment workflow.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "skills/legacy-deploy/references/ansible-playbook.md"), []byte("---\nrole: reference\n---\n# Ansible Playbook\nRun ansible playbook deploy steps.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "skills/active-deploy/SKILL.md"), []byte("---\nrole: skill\n---\n# Active Deploy\nCurrent deploy playbook using terraform.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})

	// Case A: Archive legacy-deploy/SKILL.md -> sub-asset ansible-playbook.md MUST be hidden too!
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "skills/legacy-deploy/SKILL.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "archived",
	})
	rArch, _ := eng.Recall(ctx, memory.RecallRequest{
		Query:         "ansible playbook",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	for _, tgt := range rArch.Targets {
		if tgt.TargetKey == "ws:skills/legacy-deploy/references/ansible-playbook.md" || tgt.TargetKey == "ws:skills/legacy-deploy/SKILL.md" {
			t.Fatalf("#146: archived skill or its sub-asset leaked into recall: %+v", tgt)
		}
	}

	// Case B: Mark legacy-deploy/SKILL.md as superseded by active-deploy/SKILL.md!
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "skills/legacy-deploy/SKILL.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "superseded",
		SupersededBy:    "ws:skills/active-deploy/SKILL.md",
	})
	// On "deploy playbook": active-deploy/SKILL.md matches -> legacy skill & its sub-asset MUST be hidden!
	rDep, _ := eng.Recall(ctx, memory.RecallRequest{
		Query:         "deploy playbook",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if len(rDep.Targets) == 0 || rDep.Targets[0].TargetKey != "ws:skills/active-deploy/SKILL.md" {
		t.Fatalf("#146: expected active-deploy/SKILL.md Top-1, got %+v", rDep.Targets)
	}
	for _, tgt := range rDep.Targets {
		if tgt.TargetKey == "ws:skills/legacy-deploy/references/ansible-playbook.md" || tgt.TargetKey == "ws:skills/legacy-deploy/SKILL.md" {
			t.Fatalf("#146: superseded skill sub-asset leaked alongside active successor: %+v", tgt)
		}
	}
	// With IncludeSuperseded=true: legacy-deploy/SKILL.md collapses ansible-playbook.md AND ranks strictly below active-deploy!
	rInc, _ := eng.Recall(ctx, memory.RecallRequest{
		Query:             "deploy playbook",
		Include:           []string{"targets"},
		IncludeSuperseded: true,
		SkipTelemetry:     true,
	})
	if len(rInc.Targets) < 2 || rInc.Targets[0].TargetKey != "ws:skills/active-deploy/SKILL.md" || rInc.Targets[1].TargetKey != "ws:skills/legacy-deploy/SKILL.md" {
		t.Fatalf("#146: expected active-deploy > legacy-deploy (with collapsed sub-asset), got %+v", rInc.Targets)
	}
	// On "ansible" (unique to legacy sub-asset): collapses into demoted legacy-deploy/SKILL.md (NEVER raw un-demoted sub-asset)!
	rAns, _ := eng.Recall(ctx, memory.RecallRequest{
		Query:         "ansible",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if len(rAns.Targets) != 1 || rAns.Targets[0].TargetKey != "ws:skills/legacy-deploy/SKILL.md" {
		t.Fatalf("#146: expected demoted parent legacy-deploy/SKILL.md, got %+v", rAns.Targets)
	}
	if rAns.Targets[0].ScoreBreakdown.DemotionMult > 0.30 {
		t.Fatalf("#146: expected superseded demotion <= 0.25 on lifted legacy parent, got %+v", rAns.Targets[0].ScoreBreakdown)
	}
}

func TestRound4_147_CJKTwoCharStopRuneAndBareFilenameTop1(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755)

	_ = os.WriteFile(filepath.Join(rootDir, "docs", "redis-guide.md"), []byte("# Redis Guide\nRedis 常见用法与连接池配置。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "algo-notes.md"), []byte("# Algo Notes\n排序算法与工程方法论总结。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "go-locks.md"), []byte("# Go Concurrency\nGo 锁和并发安全。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "deploy.md"), []byte("# Deploy\nBasic notes.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "deploy-master.md"), []byte("# Deploy Master\nDeploy deploy deploy production cluster.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "ops-manual.md"), []byte("# Ops Manual\nDeploy procedures and rollback deploy steps.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"})

	// Boost ops-manual.md so it would otherwise beat deploy.md without exact-filename boost.
	w := 2.0
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "docs/ops-manual.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "canonical",
		AuthorityWeight: &w,
	})
	// Mark deploy.md superseded by deploy-master.md to verify bare filename fetches it at Top-1!
	_, _ = eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/deploy.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/deploy-master.md",
	})

	// #147a: "Redis 用法" MUST NOT pull in unrelated algo-notes.md via lone rune "法"!
	rRedis, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "Redis 用法",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range rRedis.Targets {
		if tgt.TargetKey == "ws:docs/algo-notes.md" {
			t.Fatalf("#147a: unrelated algo-notes.md matched 'Redis 用法' via lone '法' rune: %+v", tgt)
		}
	}
	if len(rRedis.Targets) == 0 || rRedis.Targets[0].TargetKey != "ws:docs/redis-guide.md" {
		t.Fatalf("#147a: expected redis-guide.md Top-1, got %+v", rRedis.Targets)
	}

	// #121 regression guard: standalone 1-rune CJK "Go 锁" STILL works!
	rGo, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "Go 锁",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rGo.Targets) == 0 || rGo.Targets[0].TargetKey != "ws:docs/go-locks.md" {
		t.Fatalf("#121 regression: expected go-locks.md for 'Go 锁', got %+v", rGo.Targets)
	}

	// #147b: Bare filename query "deploy.md" MUST rank docs/deploy.md Top-1 (even though superseded)!
	rFile, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "deploy.md",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rFile.Targets) == 0 || rFile.Targets[0].TargetKey != "ws:docs/deploy.md" {
		t.Fatalf("#147b: expected docs/deploy.md Top-1 for bare filename query 'deploy.md', got %+v", rFile.Targets)
	}
	for _, tgt := range rFile.Targets {
		if tgt.TargetKey == "ws:docs/algo-notes.md" {
			t.Fatalf("#147b: bare filename 'deploy.md' leaked unrelated .md file via 'md' token: %+v", tgt)
		}
	}
}
