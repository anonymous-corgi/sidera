package index

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anonymous-corgi/sidera/internal/backup"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/fsutil"
	_ "modernc.org/sqlite"
)

const (
	sideraAppID        = 0x53445241 // "SDRA"
	schemaVersion      = 603
	defaultRecallLimit = 8
	defaultL0MaxTokens = 500
	metaHomeKey        = "home"
	metaLinksKey       = "links_computed"
	metaScanGenKey     = "scan_generation"
	metaLastScanKey    = "last_scan_at"
	metaLastVerifyKey  = "last_full_verify_at"
	fullVerifyInterval = 24 * time.Hour
	requiredTableCount = 7
)

const requiredTablesSQL = `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('sidera_meta','knowledge_roots','knowledge_targets','knowledge_links','backup_state','targets_fts','targets_fts_trigram')`

const ftsCols = `title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role`

func buildSchemaSQL() string {
	newVals := `new.rowid, new.title, new.aliases_json, new.tags_json, new.headings_text, new.enriched_summary, new.summary, new.body_excerpt, new.rel_path, new.role`
	oldVals := `old.rowid, old.title, old.aliases_json, old.tags_json, old.headings_text, old.enriched_summary, old.summary, old.body_excerpt, old.rel_path, old.role`
	ftsBlock := func(tbl, pfx, tok string) string {
		return fmt.Sprintf(`
CREATE VIRTUAL TABLE IF NOT EXISTS %s USING fts5(%s, content='knowledge_targets', content_rowid='rowid', tokenize='%s');
CREATE TRIGGER IF NOT EXISTS %s_ai AFTER INSERT ON knowledge_targets BEGIN INSERT INTO %s(rowid, %s) VALUES (%s); END;
CREATE TRIGGER IF NOT EXISTS %s_ad AFTER DELETE ON knowledge_targets BEGIN INSERT INTO %s(%s, rowid, %s) VALUES ('delete', %s); END;
CREATE TRIGGER IF NOT EXISTS %s_au AFTER UPDATE OF %s ON knowledge_targets BEGIN INSERT INTO %s(%s, rowid, %s) VALUES ('delete', %s); INSERT INTO %s(rowid, %s) VALUES (%s); END;`,
			tbl, ftsCols, tok,
			pfx, tbl, ftsCols, newVals,
			pfx, tbl, tbl, ftsCols, oldVals,
			pfx, ftsCols, tbl, tbl, ftsCols, oldVals, tbl, ftsCols, newVals,
		)
	}
	return `
CREATE TABLE IF NOT EXISTS sidera_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS knowledge_roots (
    root_id TEXT PRIMARY KEY, abs_path TEXT NOT NULL UNIQUE,
    default_role TEXT NOT NULL DEFAULT 'reference', exclude_paths_json TEXT NOT NULL DEFAULT '[]',
    role_rules_json TEXT NOT NULL DEFAULT '[]', config_hash TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS knowledge_targets (
    target_id TEXT PRIMARY KEY, target_key TEXT NOT NULL UNIQUE,
    root_id TEXT NOT NULL REFERENCES knowledge_roots(root_id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL, family_key TEXT NOT NULL DEFAULT '', parent_skill_key TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL, scope TEXT NOT NULL, title TEXT NOT NULL, summary TEXT NOT NULL,
    enriched_summary TEXT NOT NULL DEFAULT '', headings_text TEXT NOT NULL DEFAULT '', body_excerpt TEXT NOT NULL DEFAULT '',
    tags_json TEXT NOT NULL DEFAULT '[]', aliases_json TEXT NOT NULL DEFAULT '[]',
    knowledge_kind TEXT NOT NULL DEFAULT '', volatility TEXT NOT NULL DEFAULT 'evergreen',
    canonical_status TEXT NOT NULL DEFAULT 'active', superseded_by TEXT NOT NULL DEFAULT '',
    raw_canonical_status TEXT NOT NULL DEFAULT '', raw_superseded_by TEXT NOT NULL DEFAULT '',
    authority_weight REAL NOT NULL DEFAULT 1.0, verified_at TEXT NOT NULL DEFAULT '',
    content_hash TEXT NOT NULL, content_changed_at TEXT NOT NULL DEFAULT '',
    file_mtime_ns INTEGER NOT NULL DEFAULT 0, file_ctime_ns INTEGER NOT NULL DEFAULT 0,
    file_inode INTEGER NOT NULL DEFAULT 0, file_size INTEGER NOT NULL DEFAULT 0,
    stat_checked_ns INTEGER NOT NULL DEFAULT 0, backup_sha16 TEXT NOT NULL DEFAULT '',
    inlink_count INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'active',
    last_indexed_at TEXT NOT NULL, updated_at TEXT NOT NULL, UNIQUE (root_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_targets_scope_role ON knowledge_targets (scope, role, status);
CREATE INDEX IF NOT EXISTS idx_targets_family ON knowledge_targets (root_id, family_key, status);
CREATE INDEX IF NOT EXISTS idx_targets_parent_skill ON knowledge_targets (parent_skill_key, status);
CREATE TABLE IF NOT EXISTS backup_state (
    root_id TEXT NOT NULL REFERENCES knowledge_roots(root_id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    file_mtime_ns INTEGER NOT NULL DEFAULT 0, file_ctime_ns INTEGER NOT NULL DEFAULT 0,
    file_inode INTEGER NOT NULL DEFAULT 0, file_size INTEGER NOT NULL DEFAULT 0,
    stat_checked_ns INTEGER NOT NULL DEFAULT 0, backup_sha16 TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (root_id, rel_path)
);
CREATE TABLE IF NOT EXISTS knowledge_links (
    src_type TEXT NOT NULL, src_key TEXT NOT NULL, dst_key TEXT NOT NULL, link_kind TEXT NOT NULL,
    PRIMARY KEY (src_type, src_key, dst_key, link_kind)
);
CREATE INDEX IF NOT EXISTS idx_knowledge_links_dst ON knowledge_links (dst_key);` +
		ftsBlock("targets_fts", "targets", "unicode61 remove_diacritics 2") +
		ftsBlock("targets_fts_trigram", "targets_trigram", "trigram")
}

const dropAllSQL = `
DROP TRIGGER IF EXISTS targets_ai; DROP TRIGGER IF EXISTS targets_ad; DROP TRIGGER IF EXISTS targets_au;
DROP TRIGGER IF EXISTS targets_trigram_ai; DROP TRIGGER IF EXISTS targets_trigram_ad; DROP TRIGGER IF EXISTS targets_trigram_au;
DROP TABLE IF EXISTS targets_fts; DROP TABLE IF EXISTS targets_fts_trigram;
DROP TABLE IF EXISTS knowledge_links; DROP TABLE IF EXISTS backup_state;
DROP TABLE IF EXISTS knowledge_targets; DROP TABLE IF EXISTS knowledge_roots; DROP TABLE IF EXISTS sidera_meta;`

// Index is Sidera v0.6's local SQLite file index and backup facade.
type Index struct {
	cfg                   config.Config
	canonHome             string
	dbPath                string
	rw, ro                *sql.DB
	backups               *backup.Store
	clockMu               sync.RWMutex
	clockFn               func() time.Time
	lstatFn               func(string) (os.FileInfo, error)
	duringScanHook        func()
	beforeGraphHook       func()
	beforeGraphCommitHook func()
}

// Open opens or safely upgrades an owned Sidera v0.6+ cache database.
// Foreign files, unrelated SQLite DBs, home mismatches, and corrupt/transient errors
// are refused without deleting any file.
func Open(ctx context.Context, cfg config.Config) (*Index, error) { return openIndex(ctx, cfg, false) }

// OpenForRebuild opens the database allowing explicit drop-and-recreate of a
// corrupted Sidera cache (still refusing foreign files or another home's cache).
func OpenForRebuild(ctx context.Context, cfg config.Config) (*Index, error) {
	return openIndex(ctx, cfg, true)
}

func openIndex(ctx context.Context, cfg config.Config, allowCorruptRebuild bool) (*Index, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	canonHome := filepath.Clean(cfg.Home)
	if rp, err := fsutil.ResolveRootPath(cfg.Home); err == nil && rp != "" {
		canonHome = rp
	}

	dbPath, err := fsutil.ResolveRootPath(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	if fi, serr := os.Stat(dbPath); serr == nil && fi.IsDir() {
		return nil, fmt.Errorf("%w: database path %q is a directory", ErrInvalidInput, dbPath)
	}
	if err := fsutil.CheckLocalDisk(dbPath); err != nil {
		return nil, err
	}
	if err := fsutil.EnsureDir(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}

	// Non-blocking fast path for steady-state readers (recall, catalog, history, doctor, restore):
	// verify ownership, schema, WAL, integrity, and root config on the RO pool with zero flock.
	if !allowCorruptRebuild {
		if fi, serr := os.Stat(dbPath); serr == nil && fi.Size() > 0 {
			if idx, ok := tryFastOpenRO(ctx, cfg, canonHome, dbPath); ok {
				return idx, nil
			}
		}
	}

	unlock, err := fsutil.AcquireFileLock(ctx, dbPath+".lock")
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()

	rw, err := openAndEnsureSchema(ctx, dbPath, canonHome, allowCorruptRebuild)
	if err != nil {
		return nil, err
	}
	ro, err := openPool(ctx, buildDSN(dbPath, true), 4, 2)
	if err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("open ro sqlite: %w", err)
	}
	idx := &Index{
		cfg: cfg, canonHome: canonHome, dbPath: dbPath, rw: rw, ro: ro,
		backups: &backup.Store{Dir: cfg.Backup.Dir, Keep: cfg.Backup.Keep, MaxFileBytes: cfg.Backup.MaxFileBytes},
	}
	if err := idx.syncConfigRoots(ctx); err != nil {
		_ = idx.Close()
		return nil, err
	}
	return idx, nil
}

func tryFastOpenRO(ctx context.Context, cfg config.Config, canonHome, dbPath string) (*Index, bool) {
	ro, err := openPool(ctx, buildDSN(dbPath, true), 4, 2)
	if err != nil {
		return nil, false
	}
	var appID, uv, tblCnt int
	var recordedHome, jm, qc string
	ready := ro.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID) == nil && appID == sideraAppID &&
		ro.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv) == nil && uv == schemaVersion &&
		ro.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaHomeKey).Scan(&recordedHome) == nil && recordedHome == canonHome &&
		ro.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm) == nil && strings.EqualFold(strings.TrimSpace(jm), "wal") &&
		ro.QueryRowContext(ctx, requiredTablesSQL).Scan(&tblCnt) == nil && tblCnt == requiredTableCount &&
		ro.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qc) == nil && qc == "ok" &&
		rootsMatchConfig(ctx, ro, cfg.Roots)
	if !ready {
		_ = ro.Close()
		return nil, false
	}
	rw, err := openPool(ctx, buildDSN(dbPath, false), 1, 1)
	if err != nil {
		_ = ro.Close()
		return nil, false
	}
	return &Index{
		cfg: cfg, canonHome: canonHome, dbPath: dbPath, rw: rw, ro: ro,
		backups: &backup.Store{Dir: cfg.Backup.Dir, Keep: cfg.Backup.Keep, MaxFileBytes: cfg.Backup.MaxFileBytes},
	}, true
}

func rootsMatchConfig(ctx context.Context, db *sql.DB, cfgRoots []config.RootConfig) bool {
	rows, err := db.QueryContext(ctx, `SELECT root_id, abs_path, config_hash FROM knowledge_roots WHERE status = 'active'`)
	if err != nil {
		return false
	}
	defer rows.Close()
	have := make(map[string][2]string, len(cfgRoots))
	for rows.Next() {
		var id, absP, h string
		if rows.Scan(&id, &absP, &h) != nil {
			return false
		}
		have[id] = [2]string{absP, h}
	}
	if rows.Err() != nil || len(have) != len(cfgRoots) {
		return false
	}
	for _, r := range cfgRoots {
		if got, ok := have[r.ID]; !ok || got[0] != resolveRootAbs(r.Path) || got[1] != rootConfigHash(r) {
			return false
		}
	}
	return true
}

func buildDSN(dbPath string, readOnly bool) string {
	q := url.Values{}
	if readOnly {
		q.Add("mode", "ro")
		q.Add("_pragma", "busy_timeout(10000)")
		q.Add("_pragma", "query_only(ON)")
	} else {
		q.Add("_txlock", "immediate")
		q.Add("_pragma", "busy_timeout(15000)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "synchronous(NORMAL)")
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath), RawQuery: q.Encode()}).String()
}

func openPool(ctx context.Context, dsn string, maxOpen, maxIdle int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func enforceWAL(ctx context.Context, rw *sql.DB) error {
	var jm string
	if err := rw.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&jm); err != nil {
		return fmt.Errorf("enable WAL: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(jm), "wal") {
		return fmt.Errorf("failed to enable WAL mode (SQLite returned %q)", jm)
	}
	return nil
}

func applySchemaTx(ctx context.Context, rw *sql.DB, canonHome string, dropFirst bool) error {
	if !dropFirst {
		if _, err := rw.ExecContext(ctx, fmt.Sprintf(`PRAGMA application_id = %d`, sideraAppID)); err != nil {
			return fmt.Errorf("set application_id: %w", err)
		}
	}
	if err := enforceWAL(ctx, rw); err != nil {
		return err
	}
	tx, err := rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if dropFirst {
		if _, err := tx.ExecContext(ctx, dropAllSQL); err != nil {
			return fmt.Errorf("drop schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, buildSchemaSQL()); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sidera_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, metaHomeKey, canonHome); err != nil {
		return fmt.Errorf("record home in meta: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !dropFirst {
		_, _ = rw.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return nil
}

func openAndEnsureSchema(ctx context.Context, dbPath, canonHome string, allowRebuild bool) (*sql.DB, error) {
	rwDSN := buildDSN(dbPath, false)
	fi, statErr := os.Stat(dbPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("stat db %q: %w", dbPath, statErr)
	}

	isFresh := errors.Is(statErr, os.ErrNotExist) || fi.Size() == 0
	rw, err := openPool(ctx, rwDSN, 1, 1)
	if err != nil {
		return nil, fmt.Errorf("cannot open database %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if isFresh {
		if err := applySchemaTx(ctx, rw, canonHome, false); err != nil {
			_ = rw.Close()
			return nil, err
		}
		return rw, nil
	}

	// Existing non-empty file: never unlink. Require ALL THREE ownership proofs
	// (application_id == SDRA, readable user_version, readable meta home == canonHome).

	var appID, uv int
	if err := rw.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("cannot inspect database %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if err := rw.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("cannot read schema version of %q (%v); move it aside or set database: to a new path", dbPath, err)
	}

	if appID != sideraAppID {
		var legacyMeta int
		_ = rw.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sidera_meta'`).Scan(&legacyMeta)
		_ = rw.Close()
		if appID == 0 && legacyMeta == 1 && uv > 0 && uv < 600 {
			return nil, fmt.Errorf("database %q appears to be a legacy v0.5 sidera database (user_version=%d); v0.6.0 does not migrate v0.5 data — move it aside or set database: to a new path (see %s)", dbPath, uv, config.MigrationDocHintPath)
		}
		return nil, fmt.Errorf("refusing to touch non-sidera database %q (application_id=0x%08x, user_version=%d); move it aside or set database: to a dedicated cache path", dbPath, uint32(appID), uv)
	}

	var recordedHome string
	if err := rw.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaHomeKey).Scan(&recordedHome); err != nil || recordedHome == "" {
		_ = rw.Close()
		return nil, fmt.Errorf("cannot verify owner of sidera database %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if recordedHome != canonHome {
		_ = rw.Close()
		return nil, fmt.Errorf("database %q belongs to sidera home %q, not %q; move it aside or set database: to a distinct path", dbPath, recordedHome, canonHome)
	}

	// Verified owned Sidera cache for this home: rebuild transactionally in place
	// on schema version mismatch or explicit --rebuild (no unlink, no WAL split).
	if uv != schemaVersion || allowRebuild {
		if err := applySchemaTx(ctx, rw, canonHome, true); err != nil {
			_ = rw.Close()
			return nil, fmt.Errorf("rebuild sidera cache %q in place (%v); move it aside or set database: to a new path", dbPath, err)
		}
		return rw, nil
	}

	// Check integrity & required tables.
	var qc string
	var tblCnt int
	qcErr := rw.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qc)
	tblErr := rw.QueryRowContext(ctx, requiredTablesSQL).Scan(&tblCnt)
	if qcErr != nil || qc != "ok" || tblErr != nil || tblCnt != requiredTableCount {
		_ = rw.Close()
		return nil, fmt.Errorf("sidera cache %q failed integrity check (quick_check=%q, tables=%d); run 'sidera discover --rebuild', move it aside, or set database: to a new path", dbPath, qc, tblCnt)
	}

	var curJM string
	if rw.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&curJM) != nil || !strings.EqualFold(strings.TrimSpace(curJM), "wal") {
		if err := enforceWAL(ctx, rw); err != nil {
			_ = rw.Close()
			return nil, err
		}
	}
	return rw, nil
}

func (idx *Index) Close() error {
	var err error
	for _, db := range []*sql.DB{idx.ro, idx.rw} {
		if db != nil {
			if cerr := db.Close(); cerr != nil && err == nil {
				err = cerr
			}
		}
	}
	return err
}

func (idx *Index) Config() config.Config { return idx.cfg }
func (idx *Index) Backup() *backup.Store { return idx.backups }
func (idx *Index) nowRFC3339() string    { return idx.now().Format(time.RFC3339) }
func (idx *Index) SetClock(fn func() time.Time) {
	idx.clockMu.Lock()
	idx.clockFn = fn
	idx.clockMu.Unlock()
	if idx.backups != nil {
		idx.backups.Now = fn
	}
}
func (idx *Index) now() time.Time {
	idx.clockMu.RLock()
	fn := idx.clockFn
	idx.clockMu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (idx *Index) acquireDBLock(ctx context.Context) (func() error, error) {
	return fsutil.AcquireFileLock(ctx, idx.dbPath+".lock")
}
func (idx *Index) acquireScanLock(ctx context.Context) (func() error, error) {
	return fsutil.AcquireFileLock(ctx, idx.dbPath+".scan.lock")
}
func (idx *Index) tryAcquireScanLock() (func() error, bool, error) {
	return fsutil.TryAcquireFileLock(idx.dbPath + ".scan.lock")
}
func (idx *Index) lstat(path string) (os.FileInfo, error) {
	if idx.lstatFn != nil {
		return idx.lstatFn(path)
	}
	return os.Lstat(path)
}

func resolveRootAbs(p string) string {
	if rp, err := fsutil.ResolveRootPath(p); err == nil {
		return rp
	}
	return filepath.Clean(p)
}

func rootConfigHash(r config.RootConfig) string {
	b, _ := json.Marshal([]any{r.DefaultRole, cleanExcludeList(r.Exclude), r.RoleRules})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (idx *Index) syncConfigRoots(ctx context.Context) error {
	tx, err := idx.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	type desiredRoot struct {
		cfg              config.RootConfig
		absPath, cfgHash string
	}
	desired := make(map[string]desiredRoot, len(idx.cfg.Roots))
	desiredList := make([]desiredRoot, 0, len(idx.cfg.Roots))
	for _, r := range idx.cfg.Roots {
		dr := desiredRoot{r, resolveRootAbs(r.Path), rootConfigHash(r)}
		desired[r.ID] = dr
		desiredList = append(desiredList, dr)
	}

	// Delete stale or path-changed roots FIRST so renames and swaps never hit UNIQUE(abs_path).
	rows, err := tx.QueryContext(ctx, `SELECT root_id, abs_path, config_hash FROM knowledge_roots`)
	if err != nil {
		return err
	}
	existingHash := make(map[string]string)
	var toDelete []string
	for rows.Next() {
		var id, absP, h string
		if rows.Scan(&id, &absP, &h) == nil {
			if dr, ok := desired[id]; !ok || absP != dr.absPath {
				toDelete = append(toDelete, id)
			} else {
				existingHash[id] = h
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	invalidateGraph := len(toDelete) > 0
	for _, rid := range toDelete {
		likePfx := escapeSQLLike(rid) + ":%"
		if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_links WHERE src_key LIKE ? ESCAPE '\' OR dst_key LIKE ? ESCAPE '\'`, likePfx, likePfx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_roots WHERE root_id = ?`, rid); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, rootFullScannedMetaPrefix+rid); err != nil {
			return err
		}
	}

	nowStr := idx.nowRFC3339()
	for _, dr := range desiredList {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO knowledge_roots (root_id, abs_path, default_role, exclude_paths_json, role_rules_json, config_hash, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?)
			ON CONFLICT(root_id) DO UPDATE SET
				abs_path=excluded.abs_path, default_role=excluded.default_role,
				exclude_paths_json=excluded.exclude_paths_json, role_rules_json=excluded.role_rules_json,
				config_hash=excluded.config_hash, status='active', updated_at=excluded.updated_at`,
			dr.cfg.ID, dr.absPath, dr.cfg.DefaultRole,
			marshalJSONString(cleanExcludeList(dr.cfg.Exclude), "[]"),
			marshalJSONString(dr.cfg.RoleRules, "[]"),
			dr.cfgHash, nowStr, nowStr,
		); err != nil {
			return fmt.Errorf("upsert root %q: %w", dr.cfg.ID, err)
		}
		if prevH, existed := existingHash[dr.cfg.ID]; existed && prevH != dr.cfgHash {
			invalidateGraph = true
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET file_mtime_ns = 0, file_ctime_ns = 0, file_inode = 0, stat_checked_ns = 0 WHERE root_id = ?`, dr.cfg.ID); err != nil {
				return err
			}
		}
	}
	if invalidateGraph {
		if err := invalidateGraphTx(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func readMetaStr(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key string) string {
	var v string
	_ = q.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, key).Scan(&v)
	return v
}

func invalidateGraphTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, metaLinksKey); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sidera_meta (key, value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`, metaScanGenKey)
	return err
}

func (idx *Index) Doctor(ctx context.Context) (DoctorResult, error) {
	res := DoctorResult{Home: idx.cfg.Home, ConfigPath: idx.cfg.LoadedFrom, DatabasePath: idx.dbPath, BackupDir: idx.cfg.Backup.Dir, LocalDiskOK: true}
	if err := idx.ro.QueryRowContext(ctx, `SELECT sqlite_version()`).Scan(&res.SQLiteVersion); err != nil {
		return res, err
	}
	_ = idx.ro.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&res.SchemaVersion)
	_ = idx.ro.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&res.JournalMode)
	var fts, tri int
	var qc string
	res.FTS5Ready = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='targets_fts'`).Scan(&fts) == nil && fts == 1
	res.TrigramReady = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='targets_fts_trigram'`).Scan(&tri) == nil && tri == 1
	res.IntegrityOK = idx.ro.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qc) == nil && qc == "ok"
	isNet, _ := fsutil.IsNetworkFS(idx.dbPath)
	res.LocalDiskOK = !isNet
	_ = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_roots WHERE status='active'`).Scan(&res.RootCount)
	_ = idx.ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id=t.root_id WHERE t.status='active' AND r.status='active'`).Scan(&res.TargetCount)
	if idx.cfg.Backup.Keep > 0 && idx.backups != nil {
		if err := idx.backups.CheckWritable(); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("backup dir (%s) not writable: %v", idx.cfg.Backup.Dir, err))
		} else {
			res.BackupWritable = true
		}
	}
	checkDir := func(label, p string) {
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s (%s) is missing or not a directory", label, p))
		}
	}
	checkDir("home", idx.cfg.Home)
	for _, r := range idx.cfg.Roots {
		checkDir("root "+r.ID, r.Path)
	}
	return res, nil
}

func marshalJSONString(v any, fallback string) string {
	if b, err := json.Marshal(v); err == nil && string(b) != "null" {
		return string(b)
	}
	return fallback
}

func unmarshalJSONSlice[T any](raw string) []T {
	var out []T
	if strings.TrimSpace(raw) != "" && json.Unmarshal([]byte(raw), &out) == nil {
		return out
	}
	return nil
}

func unmarshalStringSlice(raw string) []string { return unmarshalJSONSlice[string](raw) }
func unmarshalRoleRules(raw string) []config.RoleRuleConfig {
	return unmarshalJSONSlice[config.RoleRuleConfig](raw)
}
