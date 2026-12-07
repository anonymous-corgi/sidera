package engine_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	_ "modernc.org/sqlite"
)

func createPreV4LegacyDB(t *testing.T, dbPath, rootDir string) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw legacy db: %v", err)
	}
	defer raw.Close()

	legacySQL := `
	PRAGMA journal_mode = WAL;
	CREATE TABLE knowledge_roots (
		root_id TEXT PRIMARY KEY,
		abs_path TEXT NOT NULL UNIQUE,
		access_mode TEXT NOT NULL,
		default_role TEXT NOT NULL DEFAULT 'reference',
		promotion_policy TEXT NOT NULL DEFAULT 'human_review',
		policy_file TEXT NOT NULL DEFAULT '',
		exclude_paths_json TEXT NOT NULL DEFAULT '[]',
		origin TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'active',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE TABLE knowledge_targets (
		target_id TEXT PRIMARY KEY,
		root_id TEXT NOT NULL,
		rel_path TEXT NOT NULL,
		role TEXT NOT NULL,
		scope TEXT NOT NULL,
		title TEXT NOT NULL,
		summary TEXT NOT NULL,
		tags_json TEXT NOT NULL DEFAULT '[]',
		content_hash TEXT NOT NULL,
		promotion_policy TEXT NOT NULL DEFAULT 'human_review',
		status TEXT NOT NULL DEFAULT 'active',
		last_indexed_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		UNIQUE (root_id, rel_path)
	);
	CREATE TABLE memories (
		id TEXT PRIMARY KEY,
		scope TEXT NOT NULL,
		source_id TEXT,
		memory_type TEXT NOT NULL,
		title TEXT NOT NULL,
		summary TEXT NOT NULL,
		tags_json TEXT NOT NULL DEFAULT '[]',
		entities_json TEXT NOT NULL DEFAULT '[]',
		payload_jsonb BLOB NOT NULL,
		status TEXT NOT NULL DEFAULT 'active',
		pinned INTEGER NOT NULL DEFAULT 0,
		confidence REAL NOT NULL DEFAULT 0.7,
		hit_count INTEGER NOT NULL DEFAULT 1,
		override_count INTEGER NOT NULL DEFAULT 0,
		valid_from TEXT NOT NULL,
		valid_until TEXT,
		superseded_by TEXT,
		source_ref TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_used_at TEXT NOT NULL,
		expires_at TEXT
	);
	CREATE TABLE proposals (
		proposal_id TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		change_kind TEXT NOT NULL DEFAULT '',
		risk_class TEXT NOT NULL DEFAULT '',
		scope TEXT NOT NULL,
		target_ref TEXT NOT NULL,
		target_path TEXT NOT NULL DEFAULT '',
		base_sha TEXT NOT NULL DEFAULT '',
		patch_rev INTEGER NOT NULL DEFAULT 1,
		signature TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL,
		rationale TEXT NOT NULL,
		payload_json TEXT NOT NULL DEFAULT '{}',
		evidence_ids_json TEXT NOT NULL DEFAULT '[]',
		discussion_json TEXT NOT NULL DEFAULT '[]',
		snapshot_id TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending',
		created_at TEXT NOT NULL,
		last_evidence_at TEXT,
		resolved_at TEXT,
		resolved_by TEXT,
		resolution_note TEXT
	);
	INSERT INTO knowledge_roots VALUES ('ws', ?, 'read_write', 'knowledge', 'human_review', '', '[]', 'config', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
	INSERT INTO knowledge_targets VALUES ('tgt_old', 'ws', 'guide.md', 'knowledge', 'root:ws', 'Legacy Guide', 'Legacy summary', '[]', 'abc123', 'human_review', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
	INSERT INTO memories VALUES ('mem_legacy', 'global', NULL, 'semantic', 'Legacy Memory', 'Must survive upgrade', '[]', '[]', jsonb('{}'), 'active', 1, 0.9, 2, 0, '2026-01-01T00:00:00Z', NULL, NULL, '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', NULL);
	PRAGMA user_version = 3;
	`
	if _, err := raw.Exec(legacySQL, rootDir); err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}
}

func TestSectionFUpgradeBackupNeedsPresaturateAndVersionGuard(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "guide.md"), []byte("# Legacy Guide\n\nUpgraded guide content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(tmp, "memory.db")
	createPreV4LegacyDB(t, dbPath, rootDir)

	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.WriteRoots = []config.RootConfig{{
		ID:              "ws",
		Path:            rootDir,
		AccessMode:      "read_write",
		DefaultRole:     "knowledge",
		PromotionPolicy: "guardian",
	}}

	eng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("upgrade pre-v4 db: %v", err)
	}

	// #129: Pre-upgrade VACUUM INTO backup must exist with legacy data intact.
	bakPath := dbPath + ".pre-v4.bak"
	if _, err := os.Stat(bakPath); err != nil {
		t.Fatalf("expected pre-v4 backup %q to exist: %v", bakPath, err)
	}
	bakDB, err := sql.Open("sqlite", bakPath)
	if err != nil {
		t.Fatalf("open backup db: %v", err)
	}
	var bakMemCount, bakTgtCount int
	_ = bakDB.QueryRow(`SELECT count(*) FROM memories`).Scan(&bakMemCount)
	_ = bakDB.QueryRow(`SELECT count(*) FROM knowledge_targets`).Scan(&bakTgtCount)
	_ = bakDB.Close()
	if bakMemCount != 1 || bakTgtCount != 1 {
		t.Fatalf("expected backup to preserve 1 memory & 1 legacy target, got mem=%d tgt=%d", bakMemCount, bakTgtCount)
	}

	// #127: Recall immediately after upgrade warns needs_presaturate and skips telemetry.
	recBefore, err := eng.Recall(ctx, memory.RecallRequest{
		Query:   "Legacy Guide",
		Include: []string{"targets"},
		Actor:   "worker-1",
	})
	if err != nil {
		t.Fatalf("recall before presaturate: %v", err)
	}
	if recBefore.Meta == nil || recBefore.Meta["needs_presaturate"] != true {
		t.Fatalf("expected meta.needs_presaturate=true before presaturate, got %+v", recBefore.Meta)
	}
	diagBefore, err := eng.Reflect(ctx, memory.ReflectRequest{Mode: "diagnose", Tasks: []string{"search_telemetry"}})
	if err != nil {
		t.Fatalf("diagnose telemetry: %v", err)
	}
	if diagBefore.SearchTelemetry != nil && diagBefore.SearchTelemetry.TotalQueries != 0 {
		t.Fatalf("expected 0 logged queries while needs_presaturate is set, got %d", diagBefore.SearchTelemetry.TotalQueries)
	}

	// Running presaturate clears needs_presaturate and restores target search.
	if _, err := eng.Discover(ctx, memory.DiscoverRequest{Mode: "presaturate"}); err != nil {
		t.Fatalf("presaturate after upgrade: %v", err)
	}
	recAfter, err := eng.Recall(ctx, memory.RecallRequest{
		Query:   "Legacy Guide",
		Include: []string{"targets"},
		Actor:   "worker-1",
	})
	if err != nil {
		t.Fatalf("recall after presaturate: %v", err)
	}
	if recAfter.Meta != nil && recAfter.Meta["needs_presaturate"] == true {
		t.Fatalf("expected needs_presaturate cleared after presaturate, got %+v", recAfter.Meta)
	}
	if len(recAfter.Targets) == 0 {
		t.Fatalf("expected upgraded target to be searchable after presaturate")
	}
	// Verify legacy memory survived upgrade.
	memRec, err := eng.Recall(ctx, memory.RecallRequest{IDs: []string{"mem_legacy"}})
	if err != nil || len(memRec.Memories) != 1 {
		t.Fatalf("expected legacy memory preserved, got len=%d err=%v", len(memRec.Memories), err)
	}
	_ = eng.Close()

	// #129: Refuse to open DB with user_version newer than binary supports.
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	if _, err := engine.Open(ctx, cfg); err == nil || !strings.Contains(err.Error(), "newer than") {
		t.Fatalf("expected open to refuse newer user_version=99, got err=%v", err)
	}
}

func TestSectionFConcurrentFirstOpenLegacyAndFresh(t *testing.T) {
	ctx := context.Background()

	// Case 1: 40 concurrent opens on a pre-v4 DB (#128).
	t.Run("legacy_upgrade_40_parallel", func(t *testing.T) {
		tmp := t.TempDir()
		rootDir := filepath.Join(tmp, "ws")
		_ = os.MkdirAll(rootDir, 0o755)
		dbPath := filepath.Join(tmp, "memory.db")
		createPreV4LegacyDB(t, dbPath, rootDir)

		cfg := config.Default()
		cfg.Database.Path = dbPath
		cfg.WriteRoots = []config.RootConfig{{
			ID:              "ws",
			Path:            rootDir,
			AccessMode:      "read_write",
			DefaultRole:     "knowledge",
			PromotionPolicy: "guardian",
		}}

		const n = 40
		errs := make(chan error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				eng, err := engine.Open(ctx, cfg)
				if err != nil {
					errs <- fmt.Errorf("worker %d open: %w", idx, err)
					return
				}
				defer eng.Close()
				if _, err := eng.Recall(ctx, memory.RecallRequest{
					Query:         "Legacy",
					SkipTelemetry: true,
				}); err != nil {
					errs <- fmt.Errorf("worker %d recall: %w", idx, err)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent legacy open failed: %v", err)
		}
	})

	// Case 2: 40 concurrent opens on a brand-new DB (#128).
	t.Run("fresh_db_40_parallel", func(t *testing.T) {
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "fresh.db")
		cfg := config.Default()
		cfg.Database.Path = dbPath

		const n = 40
		errs := make(chan error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				eng, err := engine.Open(ctx, cfg)
				if err != nil {
					errs <- fmt.Errorf("worker %d open: %w", idx, err)
					return
				}
				defer eng.Close()
				if _, err := eng.Recall(ctx, memory.RecallRequest{
					Query:         "anything",
					SkipTelemetry: true,
				}); err != nil {
					errs <- fmt.Errorf("worker %d recall: %w", idx, err)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent fresh open failed: %v", err)
		}
	})
}

func TestSectionFReadOnlyOpenSucceedsUnderHeldWriteLock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "memory.db")
	cfg := config.Default()
	cfg.Database.Path = dbPath

	// Initialize DB to current schema version first.
	initEng, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("init open: %v", err)
	}
	if _, err := initEng.Record(ctx, memory.RecordRequest{
		RecordItem: memory.RecordItem{
			Scope:   "global",
			Title:   "Concurrent Recall Fact",
			Summary: "Must be readable even when another connection holds a write lock",
		},
	}); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	_ = initEng.Close()

	// Hold an exclusive BEGIN IMMEDIATE write lock on another SQLite connection.
	locker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open locker: %v", err)
	}
	defer locker.Close()
	lockConn, err := locker.Conn(ctx)
	if err != nil {
		t.Fatalf("locker conn: %v", err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("acquire write lock: %v", err)
	}
	defer func() { _, _ = lockConn.ExecContext(context.Background(), `ROLLBACK`) }()

	// Opening a fresh engine + running SkipTelemetry recall MUST succeed with zero SQLITE_BUSY (#119).
	eng2, err := engine.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("open while write lock held: %v", err)
	}
	defer eng2.Close()

	res, err := eng2.Recall(ctx, memory.RecallRequest{
		Query:         "Concurrent Recall Fact",
		SkipTelemetry: true,
	})
	if err != nil {
		t.Fatalf("recall while write lock held: %v", err)
	}
	if len(res.Memories) != 1 {
		t.Fatalf("expected 1 memory under held write lock, got %d", len(res.Memories))
	}
}
