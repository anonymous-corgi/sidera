package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	_ "modernc.org/sqlite"
)

// OpenOptions configures database initialization and safety guards.
type OpenOptions struct {
	EnableTrigram  bool
	AllowNetworkFS bool
}

// Handles holds the write-serialized RW connection pool and a separate
// read-only (PRAGMA query_only=ON) connection pool against the same WAL DB.
type Handles struct {
	Path string
	RW   *sql.DB
	RO   *sql.DB
}

// Open initializes the SQLite database file with default safety guards.
func Open(ctx context.Context, dbPath string, enableTrigram bool) (*Handles, error) {
	return OpenWithOptions(ctx, dbPath, OpenOptions{
		EnableTrigram:  enableTrigram,
		AllowNetworkFS: false,
	})
}

// resolveRealDBPath resolves symlinks on dbPath (or its existing ancestor
// directory) so CheckLocalDisk and the adjacent .lock file both inspect the
// real filesystem backing SQLite's WAL/SHM files (#63).
func resolveRealDBPath(absPath string) string {
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return filepath.Clean(resolved)
	}
	dir := filepath.Dir(absPath)
	base := filepath.Base(absPath)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(filepath.Join(resolvedDir, base))
	}
	return filepath.Clean(absPath)
}

// OpenWithOptions initializes the SQLite database file, runs idempotent
// migrations, and returns both RW and RO pools.
func OpenWithOptions(ctx context.Context, dbPath string, opts OpenOptions) (*Handles, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	absPath = resolveRealDBPath(absPath)
	if !opts.AllowNetworkFS {
		if err := CheckLocalDisk(absPath); err != nil {
			return nil, err
		}
	}
	if err := fsutil.EnsureDir(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	rwDSN := buildDSN(absPath, false)
	rw, err := sql.Open("sqlite", rwDSN)
	if err != nil {
		return nil, fmt.Errorf("open rw sqlite: %w", err)
	}
	// Serialize writes in-process to prevent SQLITE_BUSY under concurrent goroutines.
	rw.SetMaxOpenConns(1)
	rw.SetMaxIdleConns(1)

	if err := rw.PingContext(ctx); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("ping rw sqlite: %w", err)
	}

	if err := MigratePath(ctx, absPath, rw, opts.EnableTrigram); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}

	roDSN := buildDSN(absPath, true)
	ro, err := sql.Open("sqlite", roDSN)
	if err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("open ro sqlite: %w", err)
	}
	ro.SetMaxOpenConns(4)
	ro.SetMaxIdleConns(2)

	if err := ro.PingContext(ctx); err != nil {
		_ = ro.Close()
		_ = rw.Close()
		return nil, fmt.Errorf("ping ro sqlite: %w", err)
	}

	return &Handles{
		Path: absPath,
		RW:   rw,
		RO:   ro,
	}, nil
}

// OpenReadOnly opens an existing, already-migrated SQLite database strictly
// read-only (mode=ro, PRAGMA query_only=ON) without creating parent
// directories, database files, migration lockfiles, or running migrations.
// OpenReadOnly opens an existing, already-migrated SQLite database in read-only
// mode (mode=ro&query_only=ON) without creating the database file, running
// migrations, or taking any logical write locks.
//
// Filesystem side-effect note (Arch P3b): Because Sidera uses SQLite WAL mode
// and intentionally opens without immutable=1 (so live concurrent writers are
// respected), SQLite itself may create or map empty -wal and -shm coordination
// sidecar files in the database directory when opening a cleanly closed WAL DB.
// Zero logical database rows, audit_events, Markdown files, or Sidera .lock
// files are written.
// Returns Handles with RW == nil.
func OpenReadOnly(ctx context.Context, dbPath string, opts OpenOptions) (*Handles, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	absPath = resolveRealDBPath(absPath)
	if !opts.AllowNetworkFS {
		if err := CheckLocalDisk(absPath); err != nil {
			return nil, err
		}
	}
	fi, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: database %q does not exist; run 'sidera init' or 'sidera doctor' before --dry-run", memory.ErrNotFound, absPath)
		}
		return nil, fmt.Errorf("stat db path %q: %w", absPath, err)
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("%w: database path %q is a directory", memory.ErrInvalidInput, absPath)
	}

	roDSN := buildDSN(absPath, true)
	ro, err := sql.Open("sqlite", roDSN)
	if err != nil {
		return nil, fmt.Errorf("open ro sqlite: %w", err)
	}
	ro.SetMaxOpenConns(4)
	ro.SetMaxIdleConns(2)

	if err := ro.PingContext(ctx); err != nil {
		_ = ro.Close()
		return nil, fmt.Errorf("ping ro sqlite: %w", err)
	}

	var objCount int
	if err := ro.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`).Scan(&objCount); err != nil {
		_ = ro.Close()
		return nil, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	var uv int
	if err := ro.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err != nil {
		_ = ro.Close()
		return nil, fmt.Errorf("read user_version: %w", err)
	}
	if uv > currentSchemaVersion {
		_ = ro.Close()
		return nil, fmt.Errorf("database schema user_version %d is newer than this sidera binary supports (%d); upgrade sidera before opening %q", uv, currentSchemaVersion, absPath)
	}
	if uv < currentSchemaVersion {
		_ = ro.Close()
		if uv == 0 && objCount == 0 {
			return nil, fmt.Errorf("%w: database %q is uninitialized (schema user_version 0); run 'sidera init' or 'sidera doctor' before --dry-run", memory.ErrConflict, absPath)
		}
		return nil, incompatibleLegacySchemaError(absPath, uv)
	}
	if opts.EnableTrigram {
		var triCount int
		if err := ro.QueryRowContext(ctx, `
			SELECT count(*) FROM sqlite_master
			WHERE type='table' AND name IN ('memories_fts_trigram', 'targets_fts_trigram', 'sources_fts_trigram')`).Scan(&triCount); err != nil {
			_ = ro.Close()
			return nil, fmt.Errorf("check trigram tables: %w", err)
		}
		if triCount < 3 {
			_ = ro.Close()
			return nil, fmt.Errorf("%w: database %q is missing trigram search tables; run 'sidera doctor' to initialize before --dry-run", memory.ErrConflict, absPath)
		}
	}

	return &Handles{
		Path: absPath,
		RW:   nil,
		RO:   ro,
	}, nil
}

// Close closes both database pools.
func (h *Handles) Close() error {
	var firstErr error
	if h.RO != nil {
		if err := h.RO.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if h.RW != nil {
		if err := h.RW.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// DoctorResult summarizes SQLite health and feature availability.
type DoctorResult struct {
	SQLiteVersion string `json:"sqlite_version"`
	SchemaVersion int    `json:"schema_version"`
	JournalMode   string `json:"journal_mode"`
	JSONBSupport  bool   `json:"jsonb_support"`
	FTS5Support   bool   `json:"fts5_support"`
	TrigramReady  bool   `json:"trigram_ready"`
	LocalDiskOK   bool   `json:"local_disk_ok"`
	IntegrityOK   bool   `json:"integrity_ok"`
}

// Doctor verifies SQLite version, WAL mode, JSONB, FTS5, local disk, and quick integrity.
func (h *Handles) Doctor(ctx context.Context) (DoctorResult, error) {
	var res DoctorResult
	if err := h.RO.QueryRowContext(ctx, `SELECT sqlite_version()`).Scan(&res.SQLiteVersion); err != nil {
		return res, err
	}
	_ = h.RO.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&res.SchemaVersion)
	_ = h.RO.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&res.JournalMode)

	var jsonOut string
	if err := h.RO.QueryRowContext(ctx, `SELECT json(jsonb('{"ok":true}'))`).Scan(&jsonOut); err == nil && jsonOut != "" {
		res.JSONBSupport = true
	}

	var ftsCount int
	if err := h.RO.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='memories_fts'`).Scan(&ftsCount); err == nil && ftsCount == 1 {
		res.FTS5Support = true
	}

	var trigramCount int
	if err := h.RO.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='memories_fts_trigram'`).Scan(&trigramCount); err == nil && trigramCount == 1 {
		res.TrigramReady = true
	}

	isNet, _ := IsNetworkFS(filepath.Dir(h.Path))
	res.LocalDiskOK = !isNet

	var integrity string
	if err := h.RO.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&integrity); err == nil && integrity == "ok" {
		res.IntegrityOK = true
	}
	return res, nil
}

func buildDSN(absPath string, readOnly bool) string {
	u := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absPath),
	}
	q := url.Values{}
	if readOnly {
		q.Add("mode", "ro")
		q.Add("_pragma", "busy_timeout(10000)")
		q.Add("_pragma", "query_only(ON)")
	} else {
		// #128: busy_timeout MUST be applied first before any other pragma.
		// #119: journal_mode(WAL) is checked read-only in OpenWithOptions and
		// only written when not already WAL, avoiding write-lock contention on open.
		q.Add("_txlock", "immediate")
		q.Add("_pragma", "busy_timeout(15000)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "synchronous(NORMAL)")
	}
	u.RawQuery = q.Encode()
	return u.String()
}
