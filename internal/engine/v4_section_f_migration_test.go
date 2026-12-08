package engine_test

import (
	"bytes"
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

func seedLegacySchemaDB(t *testing.T, dbPath string, userVersion int, withTables bool) {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw legacy db: %v", err)
	}
	defer raw.Close()

	if withTables {
		if _, err := raw.Exec(`
			CREATE TABLE knowledge_roots (
				root_id TEXT PRIMARY KEY,
				abs_path TEXT NOT NULL UNIQUE,
				access_mode TEXT NOT NULL,
				default_role TEXT NOT NULL DEFAULT 'reference',
				promotion_policy TEXT NOT NULL DEFAULT 'quorum',
				origin TEXT NOT NULL,
				status TEXT NOT NULL DEFAULT 'active',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			);
			INSERT INTO knowledge_roots VALUES ('ws', '/tmp/legacy-ws', 'read_write', 'knowledge', 'quorum', 'config', 'active', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
		`); err != nil {
			t.Fatalf("seed legacy tables: %v", err)
		}
	}
	if userVersion > 0 {
		if _, err := raw.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, userVersion)); err != nil {
			t.Fatalf("set user_version=%d: %v", userVersion, err)
		}
	}
}

func TestSectionFSchemaVersionGuardAndLegacyRefusal(t *testing.T) {
	ctx := context.Background()

	// 1. Fresh DB initializes atomically to schema v7 (and enables missing trigram on v7).
	t.Run("fresh_v7_and_missing_trigram_setup", func(t *testing.T) {
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "memory.db")
		cfgNoTri := config.Default()
		cfgNoTri.Database.Path = dbPath
		cfgNoTri.Search.EnableTrigram = false

		eng1, err := engine.Open(ctx, cfgNoTri)
		if err != nil {
			t.Fatalf("open fresh v7 db without trigram: %v", err)
		}
		doc1, err := eng1.Doctor(ctx)
		if err != nil || doc1.SchemaVersion != 7 || doc1.TrigramReady || !doc1.IntegrityOK {
			t.Fatalf("unexpected fresh v7 doctor (no trigram): doc=%+v err=%v", doc1, err)
		}
		_ = eng1.Close()

		// Reopening the same v7 DB with EnableTrigram=true sets up trigram cleanly.
		cfgTri := config.Default()
		cfgTri.Database.Path = dbPath
		cfgTri.Search.EnableTrigram = true
		eng2, err := engine.Open(ctx, cfgTri)
		if err != nil {
			t.Fatalf("reopen v7 db enabling trigram: %v", err)
		}
		doc2, err := eng2.Doctor(ctx)
		if err != nil || doc2.SchemaVersion != 7 || !doc2.TrigramReady || !doc2.IntegrityOK {
			t.Fatalf("unexpected v7 doctor (with trigram): doc=%+v err=%v", doc2, err)
		}
		_ = eng2.Close()

		// Future schema version (> 7) MUST be refused on Open, OpenReadOnly, and OpenForRetireRoot!
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`PRAGMA user_version = 99`); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()

		for name, fn := range map[string]func() (*engine.CoreEngine, error){
			"Open":              func() (*engine.CoreEngine, error) { return engine.Open(ctx, cfgTri) },
			"OpenReadOnly":      func() (*engine.CoreEngine, error) { return engine.OpenReadOnly(ctx, cfgTri) },
			"OpenForRetireRoot": func() (*engine.CoreEngine, error) { return engine.OpenForRetireRoot(ctx, cfgTri) },
		} {
			if e, err := fn(); err == nil {
				_ = e.Close()
				t.Fatalf("%s: expected refusal for future user_version=99", name)
			} else if !strings.Contains(err.Error(), "newer than") {
				t.Fatalf("%s: expected 'newer than' error for user_version=99, got %v", name, err)
			}
		}
	})

	// 2. Owner decision: every legacy schema (user_version 1..6, or 0 with existing tables)
	//    is refused cleanly across Open, OpenReadOnly, and OpenForRetireRoot with zero
	//    backups, zero lock files, and the DB file byte-for-byte unchanged!
	for _, tc := range []struct {
		name       string
		uv         int
		withTables bool
	}{
		{name: "v0_with_tables", uv: 0, withTables: true},
		{name: "v3_pre_v4_quorum", uv: 3, withTables: true},
		{name: "v5_legacy", uv: 5, withTables: true},
		{name: "v6_legacy", uv: 6, withTables: true},
	} {
		t.Run("refuses_"+tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "legacy.db")
			seedLegacySchemaDB(t, dbPath, tc.uv, tc.withTables)

			origBytes, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatal(err)
			}

			cfg := config.Default()
			cfg.Database.Path = dbPath

			for entryName, opener := range map[string]func() (*engine.CoreEngine, error){
				"Open":              func() (*engine.CoreEngine, error) { return engine.Open(ctx, cfg) },
				"OpenReadOnly":      func() (*engine.CoreEngine, error) { return engine.OpenReadOnly(ctx, cfg) },
				"OpenForRetireRoot": func() (*engine.CoreEngine, error) { return engine.OpenForRetireRoot(ctx, cfg) },
			} {
				e, err := opener()
				if err == nil {
					_ = e.Close()
					t.Fatalf("%s (%s): expected refusal for legacy schema uv=%d", entryName, tc.name, tc.uv)
				}
				msg := err.Error()
				if !strings.Contains(msg, dbPath) || !strings.Contains(msg, "sidera discover") ||
					!strings.Contains(msg, "SQLite-only") || strings.Contains(msg, "sidera doctor") {
					t.Fatalf("%s (%s): unexpected refusal message: %v", entryName, tc.name, err)
				}
			}

			afterBytes, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(origBytes, afterBytes) {
				t.Fatalf("%s: legacy DB bytes were modified on refused open!", tc.name)
			}
			entries, err := os.ReadDir(tmp)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "legacy.db" {
				var names []string
				for _, de := range entries {
					names = append(names, de.Name())
				}
				t.Fatalf("%s: refused open created extra files (backups/locks/sidecars): %v", tc.name, names)
			}
		})
	}
}

func TestSectionFConcurrentFirstOpenFresh(t *testing.T) {
	ctx := context.Background()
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
