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

func TestRound11_189And191_PreV4QuorumUpgradeSingleBackupAndPreV7Backup(t *testing.T) {
	ctx := context.Background()

	// 1. #189 & Arch P2a: Direct upgrade from pre-v4 DB containing BOTH a declared
	//    quorum root, an undeclared runtime quorum root, and a human_review root!
	t.Run("pre_v4_quorum_roots_and_single_backup", func(t *testing.T) {
		tmp := t.TempDir()
		wsDir := filepath.Join(tmp, "ws")
		undecDir := filepath.Join(tmp, "undeclared")
		hrDir := filepath.Join(tmp, "hr")
		for _, d := range []string{wsDir, undecDir, hrDir} {
			_ = os.MkdirAll(d, 0o755)
		}
		dbPath := filepath.Join(tmp, "memory.db")
		createPreV4LegacyDB(t, dbPath, wsDir)

		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		// Flip 'ws' to legacy 'quorum', add undeclared runtime 'quorum' root and 'hr' human_review root,
		// plus a historical proposal row to confirm history survives intact.
		for _, stmt := range []struct {
			q    string
			args []any
		}{
			{`UPDATE knowledge_roots SET promotion_policy = 'quorum' WHERE root_id = 'ws'`, nil},
			{`INSERT INTO knowledge_roots VALUES ('runtime-q', ?, 'read_write', 'knowledge', 'quorum', '', '[]', 'runtime', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, []any{undecDir}},
			{`INSERT INTO knowledge_roots VALUES ('hr', ?, 'read_write', 'knowledge', 'human_review', '', '[]', 'config', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, []any{hrDir}},
			{`INSERT INTO proposals (proposal_id, kind, change_kind, risk_class, scope, target_ref, target_path, base_sha, patch_rev, summary, rationale, payload_json, status, created_at)
			  VALUES ('P-HIST-Q', 'file_patch', 'modify', 'doc', 'docs', 'ws:guide.md', 'guide.md', '', 1, 'hist', 'hist', '{}', 'applied', '2026-01-01T00:00:00Z')`, nil},
		} {
			if _, err := raw.Exec(stmt.q, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		_ = raw.Close()

		// Simulate TWO failed opens (e.g. a trigger blocking migration) -> MUST leave ONLY ONE .pre-v4.bak!
		failDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		// Inject a bad access_mode row temporarily so v4 rebuild fails twice in a row.
		if _, err := failDB.Exec(`INSERT INTO knowledge_roots VALUES ('broken', '/tmp/broken', 'bogus_mode', 'knowledge', 'quorum', '', '[]', 'runtime', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		_ = failDB.Close()

		cfg := config.Default()
		cfg.Database.Path = dbPath
		cfg.WriteRoots = []config.RootConfig{
			{ID: "ws", Path: wsDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "guardian"},
			{ID: "hr", Path: hrDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "human_review"},
		}
		for attempt := 1; attempt <= 2; attempt++ {
			if eng, err := engine.Open(ctx, cfg); err == nil {
				_ = eng.Close()
				t.Fatalf("attempt %d: expected bogus_mode row to fail migration", attempt)
			}
		}
		baks, _ := filepath.Glob(dbPath + ".pre-v4*")
		if len(baks) != 1 || baks[0] != dbPath+".pre-v4.bak" {
			t.Fatalf("#189: two failed opens must leave exactly one .pre-v4.bak, got %v", baks)
		}

		// Remove the intentionally broken row and upgrade cleanly!
		fixDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixDB.Exec(`DELETE FROM knowledge_roots WHERE root_id = 'broken'`); err != nil {
			t.Fatal(err)
		}
		_ = fixDB.Close()

		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("#189: expected pre-v4 DB with quorum roots to upgrade cleanly, got %v", err)
		}
		defer eng.Close()

		doc, err := eng.Doctor(ctx)
		if err != nil || doc.SchemaVersion != 7 || !doc.IntegrityOK {
			t.Fatalf("#189: expected healthy v7 DB after upgrade, got doc=%+v err=%v", doc, err)
		}
		catRoots, err := eng.Catalog(ctx, memory.CatalogRequest{View: "roots"})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]memory.RootEntry{}
		for _, r := range append(catRoots.ScanRoots, catRoots.WriteRoots...) {
			byID[r.RootID] = r
		}
		if byID["ws"].PromotionPolicy != "guardian" {
			t.Fatalf("#189: declared quorum root ws should take configured guardian policy, got %+v", byID["ws"])
		}
		if byID["runtime-q"].PromotionPolicy != "read_only" {
			t.Fatalf("#189: undeclared runtime quorum root must migrate to read_only, got %+v", byID["runtime-q"])
		}
		if byID["hr"].PromotionPolicy != "human_review" {
			t.Fatalf("#189: human_review root policy must stay human_review, got %+v", byID["hr"])
		}
		// Verify legacy memory & historical proposal survived intact.
		if mems, err := eng.Recall(ctx, memory.RecallRequest{IDs: []string{"mem_legacy"}}); err != nil || len(mems.Memories) != 1 {
			t.Fatalf("#189: legacy memory lost: err=%v mems=%+v", err, mems)
		}
		if props, err := eng.Catalog(ctx, memory.CatalogRequest{View: "proposals"}); err != nil || len(props.Proposals) != 1 || props.Proposals[0].ProposalID != "P-HIST-Q" {
			t.Fatalf("#189: historical proposal lost: err=%v props=%+v", err, props)
		}
	})

	// 2. #191: v6 -> v7 upgrade writes <db>.pre-v7.bak once with proposal_evidence & memories intact!
	t.Run("v6_to_v7_creates_pre_v7_backup", func(t *testing.T) {
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "v6.db")
		cfg := config.Default()
		cfg.Database.Path = dbPath

		// Bootstrap a DB, seed a memory, then simulate v6 state (user_version=6, proposal_evidence table + last_evidence_at column).
		eng0, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng0.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{Scope: "global", Title: "V6 Fact", Summary: "Must survive v7 backup & upgrade"},
		}); err != nil {
			t.Fatal(err)
		}
		_ = eng0.Close()

		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`
			ALTER TABLE proposals ADD COLUMN last_evidence_at TEXT;
			CREATE TABLE proposal_evidence (
				evidence_id TEXT PRIMARY KEY,
				proposal_id TEXT NOT NULL,
				kind TEXT NOT NULL,
				patch_rev INTEGER NOT NULL DEFAULT 1,
				created_at TEXT NOT NULL
			);
			INSERT INTO proposal_evidence VALUES ('ev_1', 'P-1', 'verified', 1, '2026-11-01T00:00:00Z');
			PRAGMA user_version = 6;
		`); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()

		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("#191: v6 -> v7 upgrade failed: %v", err)
		}
		defer eng.Close()

		bakPath := dbPath + ".pre-v7.bak"
		if _, serr := os.Stat(bakPath); serr != nil {
			t.Fatalf("#191: expected %q backup before v7 drop: %v", bakPath, serr)
		}
		bakDB, err := sql.Open("sqlite", bakPath)
		if err != nil {
			t.Fatal(err)
		}
		var bakEvCnt, bakMemCnt, bakUV int
		_ = bakDB.QueryRow(`PRAGMA user_version`).Scan(&bakUV)
		_ = bakDB.QueryRow(`SELECT COUNT(*) FROM proposal_evidence`).Scan(&bakEvCnt)
		_ = bakDB.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&bakMemCnt)
		_ = bakDB.Close()
		if bakUV != 6 || bakEvCnt != 1 || bakMemCnt != 1 {
			t.Fatalf("#191: expected pre-v7 backup at uv=6 with 1 evidence & 1 memory, got uv=%d ev=%d mem=%d", bakUV, bakEvCnt, bakMemCnt)
		}

		// Live DB must be at v7 with proposal_evidence dropped and memory preserved.
		doc, err := eng.Doctor(ctx)
		if err != nil || doc.SchemaVersion != 7 || !doc.IntegrityOK {
			t.Fatalf("#191: expected live v7 DB, got doc=%+v err=%v", doc, err)
		}
		rec, err := eng.Recall(ctx, memory.RecallRequest{Query: "V6 Fact", SkipTelemetry: true})
		if err != nil || len(rec.Memories) != 1 {
			t.Fatalf("#191: expected V6 Fact preserved after v7 upgrade, got err=%v mems=%+v", err, rec.Memories)
		}
	})
}

func TestRound12_ArchP2_197_200_BackupVerificationRefreshAndV6QuorumSanitize(t *testing.T) {
	ctx := context.Background()

	downgradeToV6 := func(t *testing.T, dbPath string) {
		t.Helper()
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		for _, stmt := range []string{
			`ALTER TABLE proposals ADD COLUMN last_evidence_at TEXT`,
			`CREATE TABLE IF NOT EXISTS proposal_evidence (
				evidence_id TEXT PRIMARY KEY,
				proposal_id TEXT NOT NULL,
				kind TEXT NOT NULL,
				patch_rev INTEGER NOT NULL DEFAULT 1,
				created_at TEXT NOT NULL
			)`,
			`PRAGMA user_version = 6`,
		} {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("downgradeToV6 (%s): %v", stmt, err)
			}
		}
	}

	// 1. Arch P2: Empty 0-byte or corrupt leftover .pre-v7.bak / .pre-v4.bak MUST be replaced
	//    with a freshly verified readable backup, and an unreplaceable directory aborts before migration!
	t.Run("arch_p2_replaces_empty_and_corrupt_backups_and_aborts_on_dir", func(t *testing.T) {
		// (a) Empty 0-byte .pre-v7.bak
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "v6-empty.db")
		cfg := config.Default()
		cfg.Database.Path = dbPath
		eng0, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng0.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{Scope: "global", Title: "Mem P2", Summary: "Must land in verified backup"},
		}); err != nil {
			t.Fatal(err)
		}
		_ = eng0.Close()
		downgradeToV6(t, dbPath)

		bakPath := dbPath + ".pre-v7.bak"
		if err := os.WriteFile(bakPath, []byte{}, 0o644); err != nil {
			t.Fatal(err)
		}
		eng1, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("Arch P2: upgrade with empty .pre-v7.bak should replace backup and succeed, got %v", err)
		}
		_ = eng1.Close()

		fi, err := os.Stat(bakPath)
		if err != nil || fi.Size() == 0 {
			t.Fatalf("Arch P2: expected non-empty verified .pre-v7.bak, got fi=%v err=%v", fi, err)
		}
		bakDB, err := sql.Open("sqlite", bakPath)
		if err != nil {
			t.Fatal(err)
		}
		var qc string
		var bakUV, bakMems int
		_ = bakDB.QueryRow(`PRAGMA quick_check`).Scan(&qc)
		_ = bakDB.QueryRow(`PRAGMA user_version`).Scan(&bakUV)
		_ = bakDB.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&bakMems)
		_ = bakDB.Close()
		if qc != "ok" || bakUV != 6 || bakMems != 1 {
			t.Fatalf("Arch P2: expected healthy v6 backup with 1 memory, got qc=%q uv=%d mems=%d", qc, bakUV, bakMems)
		}

		// (b) Corrupt garbage .pre-v4.bak
		wsDir := filepath.Join(tmp, "ws-p2")
		_ = os.MkdirAll(wsDir, 0o755)
		preV4Path := filepath.Join(tmp, "pre-v4.db")
		createPreV4LegacyDB(t, preV4Path, wsDir)
		preV4Bak := preV4Path + ".pre-v4.bak"
		if err := os.WriteFile(preV4Bak, []byte("NOT A SQLITE DATABASE GARBAGE"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfgV4 := config.Default()
		cfgV4.Database.Path = preV4Path
		cfgV4.WriteRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian"}}
		engV4, err := engine.Open(ctx, cfgV4)
		if err != nil {
			t.Fatalf("Arch P2: upgrade with corrupt .pre-v4.bak should replace backup and succeed, got %v", err)
		}
		_ = engV4.Close()
		bakV4DB, err := sql.Open("sqlite", preV4Bak)
		if err != nil {
			t.Fatal(err)
		}
		var v4QC string
		var v4Mems int
		_ = bakV4DB.QueryRow(`PRAGMA quick_check`).Scan(&v4QC)
		_ = bakV4DB.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&v4Mems)
		_ = bakV4DB.Close()
		if v4QC != "ok" || v4Mems != 1 {
			t.Fatalf("Arch P2: expected verified .pre-v4.bak replacing garbage, got qc=%q mems=%d", v4QC, v4Mems)
		}

		// (c) Directory at .pre-v7.bak MUST abort BEFORE dropping proposal_evidence!
		dirDBPath := filepath.Join(tmp, "v6-dir.db")
		cfgDir := config.Default()
		cfgDir.Database.Path = dirDBPath
		engD0, err := engine.Open(ctx, cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		_ = engD0.Close()
		downgradeToV6(t, dirDBPath)
		if err := os.MkdirAll(dirDBPath+".pre-v7.bak", 0o755); err != nil {
			t.Fatal(err)
		}
		if engD1, err := engine.Open(ctx, cfgDir); err == nil {
			_ = engD1.Close()
			t.Fatalf("Arch P2: expected upgrade to abort when .pre-v7.bak is a directory")
		}
		rawCheck, err := sql.Open("sqlite", dirDBPath)
		if err != nil {
			t.Fatal(err)
		}
		var uvAfter, evAfter int
		_ = rawCheck.QueryRow(`PRAGMA user_version`).Scan(&uvAfter)
		_ = rawCheck.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='proposal_evidence'`).Scan(&evAfter)
		_ = rawCheck.Close()
		if uvAfter != 6 || evAfter != 1 {
			t.Fatalf("Arch P2: aborted backup must leave DB untouched at v6 with proposal_evidence intact, got uv=%d ev=%d", uvAfter, evAfter)
		}
	})

	// 2. #197: Step-back -> write new memory -> re-upgrade refreshes .pre-v7.bak (archiving S0),
	//    while 5 repeated failed attempts on an unchanged DB still leave exactly ONE backup file!
	t.Run("197_step_back_refreshes_backup_and_repeated_failures_leave_one_file", func(t *testing.T) {
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "cycle.db")
		cfg := config.Default()
		cfg.Database.Path = dbPath

		// State S0: 1 memory, downgrade to v6, upgrade -> .pre-v7.bak holds S0 (1 memory).
		eng0, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng0.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{Scope: "global", Title: "Memory S0", Summary: "Written before first upgrade"},
		}); err != nil {
			t.Fatal(err)
		}
		_ = eng0.Close()
		downgradeToV6(t, dbPath)

		eng1, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("first upgrade: %v", err)
		}
		// Step back in place, add a second memory (State S1), then upgrade again!
		if _, err := eng1.Record(ctx, memory.RecordRequest{
			RecordItem: memory.RecordItem{Scope: "global", Title: "Memory S1", Summary: "Written after step-back"},
		}); err != nil {
			t.Fatal(err)
		}
		_ = eng1.Close()
		downgradeToV6(t, dbPath)

		eng2, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("second upgrade: %v", err)
		}
		_ = eng2.Close()

		// .pre-v7.bak MUST now hold BOTH Memory S0 and Memory S1, and S0 must be archived!
		bakPath := dbPath + ".pre-v7.bak"
		bakDB, err := sql.Open("sqlite", bakPath)
		if err != nil {
			t.Fatal(err)
		}
		var memCnt int
		_ = bakDB.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&memCnt)
		_ = bakDB.Close()
		if memCnt != 2 {
			t.Fatalf("#197: expected refreshed .pre-v7.bak to hold both memories (2), got %d", memCnt)
		}
		allPreV7, _ := filepath.Glob(dbPath + ".pre-v7*.bak")
		if len(allPreV7) != 2 {
			t.Fatalf("#197: expected current .pre-v7.bak plus archived S0 backup (2 files), got %v", allPreV7)
		}

		// Five repeated failed pre-v4 attempts on an unchanged DB still leave exactly ONE .pre-v4.bak!
		wsDir := filepath.Join(tmp, "ws-5fail")
		_ = os.MkdirAll(wsDir, 0o755)
		failPath := filepath.Join(tmp, "fail5.db")
		createPreV4LegacyDB(t, failPath, wsDir)
		rawF, err := sql.Open("sqlite", failPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawF.Exec(`INSERT INTO knowledge_roots VALUES ('broken', '/tmp/broken', 'bogus_mode', 'knowledge', 'quorum', '', '[]', 'runtime', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		_ = rawF.Close()
		cfgF := config.Default()
		cfgF.Database.Path = failPath
		cfgF.WriteRoots = []config.RootConfig{{ID: "ws", Path: wsDir, AccessMode: "read_write", PromotionPolicy: "guardian"}}
		for i := 0; i < 5; i++ {
			if e, err := engine.Open(ctx, cfgF); err == nil {
				_ = e.Close()
				t.Fatalf("attempt %d: expected migration failure", i+1)
			}
		}
		baks, _ := filepath.Glob(failPath + ".pre-v4*")
		if len(baks) != 1 || baks[0] != failPath+".pre-v4.bak" {
			t.Fatalf("#197/#189: 5 failed attempts must leave exactly one .pre-v4.bak, got %v", baks)
		}
	})

	// 3. #200: v6 DB containing declared + undeclared 'quorum' roots (and quorum target rows)
	//    upgrades cleanly via upgradeToV7InTx: declared root takes config policy, undeclared becomes read_only!
	t.Run("200_v6_quorum_roots_and_targets_sanitized_in_v7_upgrade", func(t *testing.T) {
		tmp := t.TempDir()
		declDir := filepath.Join(tmp, "decl")
		undecDir := filepath.Join(tmp, "undec")
		for _, d := range []string{declDir, undecDir} {
			_ = os.MkdirAll(d, 0o755)
		}
		dbPath := filepath.Join(tmp, "v6-quorum.db")
		cfgInit := config.Default()
		cfgInit.Database.Path = dbPath
		eng0, err := engine.Open(ctx, cfgInit)
		if err != nil {
			t.Fatal(err)
		}
		_ = eng0.Close()

		// Rebuild knowledge_roots + knowledge_targets with legacy v6 CHECK permitting 'quorum',
		// insert declared & undeclared 'quorum' roots + target rows, and set user_version = 6.
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []struct {
			q    string
			args []any
		}{
			{`PRAGMA foreign_keys = OFF`, nil},
			{`DROP TABLE knowledge_roots`, nil},
			{`CREATE TABLE knowledge_roots (
				root_id TEXT PRIMARY KEY,
				abs_path TEXT NOT NULL UNIQUE,
				access_mode TEXT NOT NULL CHECK (access_mode IN ('scan_only', 'write_target', 'read_write')),
				default_role TEXT NOT NULL DEFAULT 'reference',
				promotion_policy TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'guardian', 'quorum')),
				policy_file TEXT NOT NULL DEFAULT '',
				exclude_paths_json TEXT NOT NULL DEFAULT '[]',
				role_rules_json TEXT NOT NULL DEFAULT '[]',
				origin TEXT NOT NULL CHECK (origin IN ('config', 'presaturate', 'runtime')),
				status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`, nil},
			{`INSERT INTO knowledge_roots VALUES ('ws', ?, 'read_write', 'knowledge', 'quorum', '', '[]', '[]', 'config', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, []any{declDir}},
			{`INSERT INTO knowledge_roots VALUES ('undec-q', ?, 'read_write', 'knowledge', 'quorum', '', '[]', '[]', 'runtime', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, []any{undecDir}},
			{`DROP TRIGGER IF EXISTS targets_ai`, nil},
			{`DROP TRIGGER IF EXISTS targets_ad`, nil},
			{`DROP TRIGGER IF EXISTS targets_au`, nil},
			{`DROP TRIGGER IF EXISTS targets_trigram_ai`, nil},
			{`DROP TRIGGER IF EXISTS targets_trigram_ad`, nil},
			{`DROP TRIGGER IF EXISTS targets_trigram_au`, nil},
			{`ALTER TABLE knowledge_targets RENAME TO knowledge_targets_old`, nil},
			{`CREATE TABLE knowledge_targets AS SELECT * FROM knowledge_targets_old`, nil},
			{`DROP TABLE knowledge_targets_old`, nil},
			{`INSERT INTO knowledge_targets (
				target_id, target_key, root_id, rel_path, family_key, parent_skill_key, role, scope,
				title, summary, enriched_summary, headings_text, body_excerpt, tags_json, aliases_json,
				knowledge_kind, volatility, canonical_status, superseded_by, authority_weight,
				verified_at, enriched_hash, content_hash, content_changed_at, inlink_count,
				promotion_policy, status, last_indexed_at, updated_at
			) VALUES (
				'tgt_q_1', 'undec-q:doc.md', 'undec-q', 'doc.md', 'doc.md', '', 'knowledge', 'root:undec-q',
				'Legacy Q Doc', 'summary', '', '', '', '[]', '[]',
				'', 'evergreen', 'active', '', 1.0,
				'', '', 'abc', '2026-01-01T00:00:00Z', 0,
				'quorum', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'
			)`, nil},
			{`ALTER TABLE proposals ADD COLUMN last_evidence_at TEXT`, nil},
			{`CREATE TABLE IF NOT EXISTS proposal_evidence (evidence_id TEXT PRIMARY KEY, proposal_id TEXT NOT NULL, kind TEXT NOT NULL, patch_rev INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL)`, nil},
			{`PRAGMA user_version = 6`, nil},
		} {
			if _, err := raw.Exec(stmt.q, stmt.args...); err != nil {
				t.Fatalf("#200 setup (%s): %v", stmt.q, err)
			}
		}
		_ = raw.Close()

		cfg := config.Default()
		cfg.Database.Path = dbPath
		cfg.WriteRoots = []config.RootConfig{{
			ID: "ws", Path: declDir, AccessMode: "read_write", DefaultRole: "knowledge", PromotionPolicy: "guardian",
		}}
		eng, err := engine.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("#200: v6 DB with quorum roots failed to open at v7: %v", err)
		}
		defer eng.Close()

		catRoots, err := eng.Catalog(ctx, memory.CatalogRequest{View: "roots"})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]memory.RootEntry{}
		for _, r := range append(catRoots.ScanRoots, catRoots.WriteRoots...) {
			byID[r.RootID] = r
		}
		if byID["ws"].PromotionPolicy != "guardian" {
			t.Fatalf("#200: declared quorum root ws must take configured guardian policy, got %+v", byID["ws"])
		}
		if byID["undec-q"].PromotionPolicy != "read_only" {
			t.Fatalf("#200: undeclared quorum root undec-q must be sanitized to read_only in v7 upgrade, got %+v", byID["undec-q"])
		}
		rawAfter, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var tgtPol string
		_ = rawAfter.QueryRow(`SELECT promotion_policy FROM knowledge_targets WHERE target_key = 'undec-q:doc.md'`).Scan(&tgtPol)
		_ = rawAfter.Close()
		if tgtPol != "read_only" {
			t.Fatalf("#200: undeclared quorum target row must be sanitized to read_only in v7 upgrade, got %q", tgtPol)
		}
	})
}
