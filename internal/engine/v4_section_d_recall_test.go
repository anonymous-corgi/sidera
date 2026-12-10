package engine_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	_ "modernc.org/sqlite"
)

func TestSectionD116_117_122_ProportionalBM25SupersededInvariantExplicitFilterAndExplain(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(rootDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	// #117: Unversioned superseded doc "runbook.md" whose stem matches query "runbook deploy"
	// MUST NOT get ExplicitVersion=true and MUST be hidden by default (#122) and capped below
	// its successor when IncludeSuperseded=true (#116)!
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "runbook.md"), []byte("# Runbook Deploy\n\nrunbook deploy runbook deploy runbook deploy checklist.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "deploy-guide.md"), []byte("# Deploy Guide\n\nNew deployment guide for production services.\n"), 0o644)

	// Explicit versioned doc for #117 positive check.
	_ = os.WriteFile(filepath.Join(rootDir, "docs", "deploy-v1.md"), []byte("# Deploy V1\n\nLegacy v1 deploy instructions.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	// Mark runbook.md as explicitly superseded by deploy-guide.md.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:         "upsert_target",
		RootID:       "ws",
		RelPath:      "docs/runbook.md",
		Actor:        "guardian-agent",
		SupersededBy: "ws:docs/deploy-guide.md",
	}); err != nil {
		t.Fatal(err)
	}

	// #117 + #122: Querying "runbook deploy" (ordinary words, no filename extension or version token)
	// MUST NOT treat runbook.md as explicit AND MUST hide explicitly superseded runbook.md by default!
	rDefault, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "runbook deploy",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range rDefault.Targets {
		if tgt.TargetKey == "ws:docs/runbook.md" {
			t.Fatalf("#117/#122: explicitly superseded unversioned runbook.md leaked into default Recall: %+v", tgt)
		}
	}

	// #116: With IncludeSuperseded=true, runbook.md appears, is NOT explicit, AND MUST rank strictly below deploy-guide.md!
	rInc, err := eng.Recall(ctx, memory.RecallRequest{
		Query:             "runbook deploy",
		Include:           []string{"targets"},
		IncludeSuperseded: true,
		Explain:           true,
		SkipTelemetry:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	idxOld, idxNew := -1, -1
	for i, tgt := range rInc.Targets {
		if tgt.TargetKey == "ws:docs/runbook.md" {
			idxOld = i
			if tgt.ScoreBreakdown == nil || tgt.ScoreBreakdown.ExplicitVersion {
				t.Fatalf("#117: ordinary stem match 'runbook' wrongly set ExplicitVersion=true: %+v", tgt.ScoreBreakdown)
			}
		}
		if tgt.TargetKey == "ws:docs/deploy-guide.md" {
			idxNew = i
		}
	}
	if idxNew < 0 || idxOld < 0 {
		t.Fatalf("expected both deploy-guide.md and runbook.md with IncludeSuperseded=true, got %+v", rInc.Targets)
	}
	if idxOld < idxNew {
		t.Fatalf("#116: superseded runbook.md (idx=%d, score=%v) outranked its successor deploy-guide.md (idx=%d, score=%v)",
			idxOld, rInc.Targets[idxOld].Score, idxNew, rInc.Targets[idxNew].Score)
	}

	// #117 positive: Querying exact filename with extension "runbook.md" DOES target it explicitly!
	rExplicitFile, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "runbook.md",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rExplicitFile.Targets) == 0 || rExplicitFile.Targets[0].TargetKey != "ws:docs/runbook.md" || !rExplicitFile.Targets[0].ScoreBreakdown.ExplicitVersion {
		t.Fatalf("#117: exact filename with extension 'runbook.md' should explicitly surface runbook.md, got %+v", rExplicitFile.Targets)
	}

	// #122: Complete memory --explain & SQL tag filter BEFORE LIMIT 200!
	conf := 0.85
	pinned := true
	for i := 0; i < 210; i++ {
		tags := []string{"common"}
		if i == 209 {
			tags = []string{"needle-tag"}
		}
		if _, err := eng.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{
				Decision:   "ADD",
				Mode:       "force",
				Scope:      "ops",
				MemoryType: "semantic",
				Title:      fmt.Sprintf("Deploy checklist item %03d", i),
				Summary:    fmt.Sprintf("Standard production deployment checklist step %03d", i),
				Tags:       tags,
				Confidence: &conf,
				Pinned:     &pinned,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	rTag, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "deployment checklist",
		Tags:          []string{"needle-tag"},
		Include:       []string{"memories"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rTag.Memories) != 1 {
		t.Fatalf("#122/#87: SQL tag filter before FTS LIMIT 200 failed, got %d memories", len(rTag.Memories))
	}
	bd := rTag.Memories[0].ScoreBreakdown
	if bd == nil || bd.Confidence != 0.85 || bd.HitFactor <= 0 || bd.PinMult != 1.20 || bd.StatusMult != 1.0 {
		t.Fatalf("#122: incomplete memory ScoreBreakdown: %+v", bd)
	}
	expectedFinal := bd.Relevance * bd.ScopeBoost * bd.PriorClamped * bd.Confidence * bd.HitFactor * bd.FreshnessMult * bd.DemotionMult
	if math.Abs(expectedFinal-bd.FinalScore) > 1e-9 {
		t.Fatalf("#122: memory ScoreBreakdown factors multiply to %v != FinalScore %v", expectedFinal, bd.FinalScore)
	}
}

func TestSectionD118_SubassetParentLiftingRespectsFiltersAndDemotion(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "skills/archived-skill/references"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootDir, "skills/penalized-skill/references"), 0o755)

	_ = os.WriteFile(filepath.Join(rootDir, "skills/archived-skill/SKILL.md"), []byte("---\nrole: skill\nscope: team-a\n---\n# Archived Skill\nOld skill.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "skills/archived-skill/references/guide.md"), []byte("---\nrole: reference\nscope: team-a\n---\n# Zyxel Quantum Widget\nUnique token zyxelquantumwidget.\n"), 0o644)

	_ = os.WriteFile(filepath.Join(rootDir, "skills/penalized-skill/SKILL.md"), []byte("---\nrole: skill\nscope: team-b\n---\n# Penalized Skill\nParent skill.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "skills/penalized-skill/references/ref.md"), []byte("---\nrole: reference\nscope: team-b\n---\n# Hyperion Flux Guide\nUnique token hyperionfluxguide.\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	// Archive archived-skill/SKILL.md.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:            "upsert_target",
		RootID:          "ws",
		RelPath:         "skills/archived-skill/SKILL.md",
		Actor:           "guardian-agent",
		CanonicalStatus: "archived",
	}); err != nil {
		t.Fatal(err)
	}

	// #118: Searching sub-asset of archived parent MUST NOT resurrect archived SKILL.md!
	rArch, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "zyxelquantumwidget",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range rArch.Targets {
		if tgt.TargetKey == "ws:skills/archived-skill/SKILL.md" {
			t.Fatalf("#118: archived parent SKILL.md was resurrected via sub-asset lift!")
		}
	}

	// #118: Penalized parent SKILL.md lifted from sub-asset MUST inherit parent's own demotion!
	rClean, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "hyperionfluxguide",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil || len(rClean.Targets) == 0 || rClean.Targets[0].TargetKey != "ws:skills/penalized-skill/SKILL.md" {
		t.Fatalf("expected lifted parent SKILL.md, got err=%v targets=%+v", err, rClean.Targets)
	}
	cleanScore := rClean.Targets[0].Score
	if !rClean.Targets[0].ScoreBreakdown.LiftedFromSubasset || rClean.Targets[0].ScoreBreakdown.SubassetLift <= 0 {
		t.Fatalf("#118: expected LiftedFromSubasset=true in ScoreBreakdown, got %+v", rClean.Targets[0].ScoreBreakdown)
	}

	// Now record misleading feedback on the parent SKILL.md from 3 distinct actors!
	for _, act := range []string{"w1", "w2", "w3"} {
		if _, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode:  "feedback",
			Actor: act,
			Feedback: &memory.TargetFeedbackInput{
				TargetKey: "ws:skills/penalized-skill/SKILL.md",
				Signal:    "misleading",
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	rPen, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "hyperionfluxguide",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil || len(rPen.Targets) == 0 {
		t.Fatal(err)
	}
	if rPen.Targets[0].Score >= cleanScore*0.6 {
		t.Fatalf("#118: lifted parent bypassed its own misleading demotion: clean=%v penalized=%v", cleanScore, rPen.Targets[0].Score)
	}
}

func TestSectionD120_121_119_FeedbackDedupeAutoClearDecaySingleCJKAndTelemetryDrop(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(rootDir, 0o755)
	lockDoc := filepath.Join(rootDir, "go-mutex.md")
	_ = os.WriteFile(lockDoc, []byte("# Go 并发锁指南\n\n使用 sync.Mutex 加锁避免数据竞争。\n"), 0o644)

	dbPath := filepath.Join(tmp, "memory.db")
	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}

	// #121: Mixed query "Go 锁" with single-rune CJK char "锁" MUST find the doc!
	rCJK, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "Go 锁",
		Include:       []string{"targets"},
		SkipTelemetry: true,
	})
	if err != nil || len(rCJK.Targets) == 0 || rCJK.Targets[0].TargetKey != "ws:go-mutex.md" {
		t.Fatalf("#121: mixed single-rune CJK query 'Go 锁' missed target: err=%v targets=%+v", err, rCJK.Targets)
	}
	baseScore := rCJK.Targets[0].Score

	// #120: Repeated misleading from SAME actor on same day is deduped to 1!
	for i := 0; i < 5; i++ {
		fb, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode:  "feedback",
			Actor: "worker-spam",
			Feedback: &memory.TargetFeedbackInput{
				TargetKey: "ws:go-mutex.md",
				Signal:    "misleading",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && fb.Meta["deduped"] != true {
			t.Fatalf("#120: expected repeat misleading from same actor/day to be deduped, got %+v", fb.Meta)
		}
		if fb.FeedbackTarget.NegativeCount != 1 {
			t.Fatalf("#120: expected deduped NegativeCount=1, got %d", fb.FeedbackTarget.NegativeCount)
		}
	}

	// #120 + #237 (Decision 9): clear_misleading refuses default actor "cli" and succeeds for named actors.
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "cli",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ws:go-mutex.md",
			Signal:    "clear_misleading",
		},
	}); err == nil {
		t.Fatalf("#237: default actor 'cli' should not be allowed to clear_misleading")
	}
	cleared, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "guardian-agent",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ws:go-mutex.md",
			Signal:    "clear_misleading",
		},
	})
	if err != nil || cleared.FeedbackTarget.NegativeCount != 0 {
		t.Fatalf("#120: clear_misleading failed: err=%v target=%+v", err, cleared.FeedbackTarget)
	}

	// #120: Re-report misleading, then edit the file and re-index -> auto-clears misleading on hash change!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "feedback",
		Actor: "worker-spam",
		Feedback: &memory.TargetFeedbackInput{
			TargetKey: "ws:go-mutex.md",
			Signal:    "misleading",
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(lockDoc, []byte("# Go 并发锁指南 (Fixed)\n\n使用 sync.Mutex 与 RWMutex 正确加锁。\n"), 0o644)
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate", Actor: "guardian-agent"}); err != nil {
		t.Fatal(err)
	}
	rFixed, err := eng.Recall(ctx, memory.RecallRequest{
		Query:         "Go 锁",
		Include:       []string{"targets"},
		Explain:       true,
		SkipTelemetry: true,
	})
	if err != nil || len(rFixed.Targets) == 0 {
		t.Fatal(err)
	}
	if rFixed.Targets[0].NegativeCount != 0 || rFixed.Targets[0].ScoreBreakdown.DemotionMult < 0.99 {
		t.Fatalf("#120: editing file did not auto-clear misleading feedback: neg=%d dem=%v (base=%v)",
			rFixed.Targets[0].NegativeCount, rFixed.Targets[0].ScoreBreakdown.DemotionMult, baseScore)
	}

	// #119: Telemetry drops quickly (<1s) when an external writer holds BEGIN IMMEDIATE lock!
	holder, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	conn, err := holder.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	rHeld, err := eng.Recall(ctx, memory.RecallRequest{
		Query:   "Go 锁",
		Actor:   "worker-1",
		Include: []string{"targets"},
	})
	elapsed := time.Since(t0)
	_, _ = conn.ExecContext(ctx, "ROLLBACK")
	if err != nil || len(rHeld.Targets) == 0 {
		t.Fatalf("#119: Recall failed under held write lock: err=%v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("#119: Recall telemetry stalled behind write lock for %v (expected <2s drop)", elapsed)
	}
}
