package engine_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	_ "modernc.org/sqlite"
)

func TestSectionE123_124_ScopeFilterBeforeLimitAndZeroHitClearsOnFix(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(rootDir, "alpha"), 0o755)
	_ = os.MkdirAll(filepath.Join(rootDir, "beta"), 0o755)

	// 110 files in scope "alpha", 8 files in scope "beta" (total 118 > LIMIT 100).
	for i := 0; i < 110; i++ {
		_ = os.WriteFile(filepath.Join(rootDir, "alpha", fmt.Sprintf("a-%03d.md", i)),
			[]byte(fmt.Sprintf("---\nscope: team:alpha\n---\n# Alpha %03d\nBody\n", i)), 0o644)
	}
	for i := 0; i < 8; i++ {
		_ = os.WriteFile(filepath.Join(rootDir, "beta", fmt.Sprintf("b-%02d.md", i)),
			[]byte(fmt.Sprintf("---\nscope: team:beta\n---\n# Beta %02d\nBody\n", i)), 0o644)
	}

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// #123: Scoped diagnose for team:beta MUST return all 8 targets (not crowded out by 110 alpha rows)!
	diagBeta, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "diagnose",
		Scope: "team:beta",
		Tasks: []string{"unenriched_targets"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagBeta.UnenrichedTargets) != 8 || diagBeta.Meta["unenriched_targets_total"] != 8 || diagBeta.Meta["unenriched_targets_truncated"] != false {
		t.Fatalf("#123: expected 8 unenriched targets for team:beta (total=8, truncated=false), got len=%d meta=%+v", len(diagBeta.UnenrichedTargets), diagBeta.Meta)
	}

	// Unscoped diagnose returns 100 with total=118, truncated=true.
	diagAll, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:  "diagnose",
		Tasks: []string{"unenriched_targets"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagAll.UnenrichedTargets) != 100 || diagAll.Meta["unenriched_targets_total"] != 118 || diagAll.Meta["unenriched_targets_truncated"] != true {
		t.Fatalf("#123: expected 100/118 truncated=true, got len=%d meta=%+v", len(diagAll.UnenrichedTargets), diagAll.Meta)
	}

	// #124: Zero-hit query appears initially, then clears once a subsequent run hits!
	if _, err := eng.Recall(ctx, memory.RecallRequest{
		Query:   "kryptonfluxwidget",
		Actor:   "worker-1",
		Include: []string{"targets"},
	}); err != nil {
		t.Fatal(err)
	}
	diagZero1, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
	if err != nil {
		t.Fatal(err)
	}
	if diagZero1.SearchTelemetry == nil || len(diagZero1.SearchTelemetry.ZeroHitQueries) != 1 || diagZero1.SearchTelemetry.ZeroHitQueries[0].LastZeroAt == "" {
		t.Fatalf("#124: expected 1 zero-hit query with last_zero_at, got %+v", diagZero1.SearchTelemetry)
	}

	// Add alias so query now succeeds!
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{
		Mode:    "upsert_target",
		RootID:  "ws",
		RelPath: "beta/b-00.md",
		Actor:   "guardian-agent",
		Aliases: []string{"kryptonfluxwidget"},
	}); err != nil {
		t.Fatal(err)
	}
	// Run query again -> now gets a hit!
	rFix, err := eng.Recall(ctx, memory.RecallRequest{
		Query:   "kryptonfluxwidget",
		Actor:   "worker-1",
		Include: []string{"targets"},
	})
	if err != nil || len(rFix.Targets) == 0 {
		t.Fatalf("expected hit after adding alias: err=%v targets=%+v", err, rFix.Targets)
	}
	diagZero2, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diagZero2.SearchTelemetry.ZeroHitQueries) != 0 {
		t.Fatalf("#124: expected zero-hit query to clear once latest run succeeded, still got %+v", diagZero2.SearchTelemetry.ZeroHitQueries)
	}
}

func TestSectionE125_MultiSupersedeAndDismissals(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(rootDir, 0o755)
	gonePath := filepath.Join(rootDir, "gone.md")
	_ = os.WriteFile(gonePath, []byte("# Gone\n"), 0o644)

	cfg := config.Default()
	cfg.Database.Path = filepath.Join(tmp, "memory.db")
	cfg.Lifecycle.OverrideSuspectThresh = 1
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// Create 2 duplicate pairs + 1 override suspect.
	rec := func(scope, title, summary string) string {
		r, err := eng.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{
				Decision:   "ADD",
				Mode:       "force",
				Scope:      scope,
				MemoryType: "semantic",
				Title:      title,
				Summary:    summary,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r.MemoryID
	}
	mA := rec("ops", "Restart nginx safely", "Always test nginx config with nginx -t before reloading nginx service")
	mB := rec("ops", "Restart nginx safely", "Always test nginx config with nginx -t before reloading nginx service")
	mC := rec("db", "Vacuum sqlite wal", "Run pragma wal_checkpoint truncate after bulk sqlite deletes")
	mD := rec("db", "Vacuum sqlite wal", "Run pragma wal_checkpoint truncate after bulk sqlite deletes")
	mSus := rec("net", "DNS timeout", "Use 1.1.1.1 resolver")
	if _, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{Op: "override", TargetID: mSus, Reason: "flaky"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(gonePath)

	diag0, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"duplicates", "suspects", "drift"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag0.DuplicatePairs) != 2 || len(diag0.OverrideSuspects) != 1 || len(diag0.FileDrift) != 1 {
		t.Fatalf("expected 2 dup pairs, 1 suspect, 1 drift; got dups=%d sus=%d drift=%d",
			len(diag0.DuplicatePairs), len(diag0.OverrideSuspects), len(diag0.FileDrift))
	}
	// Deterministic ordering: scope "db" MUST come before scope "ops"!
	if diag0.DuplicatePairs[0].Scope != "db" || diag0.DuplicatePairs[1].Scope != "ops" {
		t.Fatalf("#125: duplicate_pairs not deterministically ordered by scope: %+v", diag0.DuplicatePairs)
	}

	// #125: Multi-supersede merges (mA, mB) atomically in one call!
	supResp, err := eng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Decision:     "SUPERSEDE",
			TargetID:     mA,
			SupersedeIDs: []string{mB},
			Title:        "Restart nginx safely (merged)",
			Summary:      "Run nginx -t before systemctl reload nginx.",
		},
	})
	if err != nil {
		t.Fatalf("#125 multi-supersede failed: %v", err)
	}
	if supResp.MemoryID == "" {
		t.Fatal("expected new merged memory ID")
	}

	// #125: Worker cannot dismiss; guardian can dismiss remaining dup pair (reversed order mD|mC!), suspect, and missing target!
	if _, err := eng.Reflect(ctx, memory.ReflectRequest{
		Mode:    "dismiss",
		Actor:   "worker-1",
		Dismiss: &memory.DismissInput{Kind: "override_suspect", Key: mSus},
	}); err == nil {
		t.Fatalf("#125: expected worker dismiss to be forbidden")
	}
	for _, d := range []memory.DismissInput{
		{Kind: "duplicate_pair", Key: mD + "|" + mC, Reason: "intentionally distinct"},
		{Kind: "override_suspect", Key: mSus, Reason: "reviewed and still valid"},
		{Kind: "missing_target", Key: "ws:gone.md", Reason: "intentionally removed"},
	} {
		dd := d
		if _, err := eng.Reflect(ctx, memory.ReflectRequest{
			Mode:    "dismiss",
			Actor:   "guardian-agent",
			Dismiss: &dd,
		}); err != nil {
			t.Fatalf("#125 dismiss %+v failed: %v", d, err)
		}
	}

	diag1, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"duplicates", "suspects", "drift"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag1.DuplicatePairs) != 0 || len(diag1.OverrideSuspects) != 0 || len(diag1.FileDrift) != 0 {
		t.Fatalf("#125: expected 0 findings after multi-supersede + dismiss, got dups=%d sus=%d drift=%d",
			len(diag1.DuplicatePairs), len(diag1.OverrideSuspects), len(diag1.FileDrift))
	}
}

func TestSectionE126_ReadOnlyDiagnoseModTimeStaleStatefulAndStaleMemoriesCap(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(rootDir, 0o755)

	// Stateful file whose filesystem mtime is 120 days old (#126).
	statefulPath := filepath.Join(rootDir, "hosts-inventory.md")
	_ = os.WriteFile(statefulPath, []byte("# Hosts Inventory\n\nServer A\n"), 0o644)
	oldTime := time.Now().UTC().AddDate(0, 0, -120)
	if err := os.Chtimes(statefulPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "memory.db")
	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.Search.StatefulStaleDays = 90
	cfg.Search.RecallLogRetentionDays = 90
	cfg.ScanRoots = []config.RootConfig{{ID: "ws", Path: rootDir, AccessMode: "scan_only"}}
	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatal(err)
	}

	// #126: Create 110 already-expired memories to verify stale_memories cap=100 + Meta!
	pastExp := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	for i := 0; i < 110; i++ {
		if _, err := eng.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{
				Decision:   "ADD",
				Mode:       "force",
				Scope:      "ephemeral",
				MemoryType: "episodic",
				Title:      fmt.Sprintf("Expired item %03d", i),
				Summary:    fmt.Sprintf("Temp note %03d", i),
				ExpiresAt:  pastExp,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Plant an old >120d recall_log row directly and then hold BEGIN IMMEDIATE write lock!
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	oldLogTS := time.Now().UTC().AddDate(0, 0, -120).Format(time.RFC3339)
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO recall_logs (log_id, query, query_hash, scope, layers_json, memory_hits, target_hits, source_hits, top_target_keys, top_memory_ids, top_score, actor, day_utc, created_at)
		VALUES ('qlog_old', 'ancient query', 'abc', '', '["targets"]', 0, 0, 0, '[]', '[]', 0, 'worker', '2025-01-01', ?)`, oldLogTS); err != nil {
		t.Fatal(err)
	}

	// Hold exclusive write lock while calling Reflect(mode="diagnose") -> MUST succeed fast & read-only (#126)!
	conn, err := rawDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	diag, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose"})
	elapsed := time.Since(t0)
	_, _ = conn.ExecContext(ctx, "ROLLBACK")
	if err != nil {
		t.Fatalf("#126: diagnose failed under write lock: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("#126: diagnose blocked on write lock for %v (not strictly read-only!)", elapsed)
	}
	if len(diag.StaleStatefulTargets) != 1 || diag.StaleStatefulTargets[0].TargetKey != "ws:hosts-inventory.md" {
		t.Fatalf("#126: expected mtime-initialized stale stateful target, got %+v", diag.StaleStatefulTargets)
	}
	if len(diag.StaleMemories) != 100 || diag.Meta["stale_memories_total"] != 110 || diag.Meta["stale_memories_truncated"] != true {
		t.Fatalf("#126: expected stale_memories capped at 100/110, got len=%d meta=%+v", len(diag.StaleMemories), diag.Meta)
	}

	// Verify old recall_log was NOT deleted by read-only diagnose, and IS pruned by prune_telemetry!
	var cnt int
	_ = rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM recall_logs WHERE log_id = 'qlog_old'`).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("#126: read-only diagnose mutated recall_logs!")
	}
	pruneResp, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "prune_telemetry"})
	if err != nil {
		t.Fatal(err)
	}
	if pruneResp.Meta["pruned_recall_logs"] != int64(1) {
		t.Fatalf("#126: expected prune_telemetry to prune 1 old row, got %+v", pruneResp.Meta)
	}
}
