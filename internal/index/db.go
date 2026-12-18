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
	sideraAppID          = 0x53445241 // "SDRA"
	schemaVersion        = config.SchemaVersion
	defaultRecallLimit   = 8
	defaultL0MaxTokens   = 500
	metaHomeKey          = "home"
	metaConfigHomeKey    = "config_home"
	metaLinksKey         = "links_computed"
	metaScanGenKey       = "scan_generation"
	metaLastScanKey      = "last_scan_at"
	metaLastVerifyPrefix = "last_full_verify_at:"
	fullVerifyInterval   = 24 * time.Hour
	requiredTableCount   = 7
)

const requiredTablesSQL = `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('sidera_meta','knowledge_roots','knowledge_targets','knowledge_links','backup_state','targets_fts','targets_fts_trigram')`

const ftsCols = `title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role`

func buildSchemaSQL() string {
	newVals := `new.rowid, new.title, new.aliases_json, new.tags_json, new.headings_text, new.enriched_summary, new.summary, new.body_excerpt, new.rel_path, new.role`
	oldVals := `old.rowid, old.title, old.aliases_json, old.tags_json, old.headings_text, old.enriched_summary, old.summary, old.body_excerpt, old.rel_path, old.role`
	fts := func(tbl, pfx, tok string) string {
		return fmt.Sprintf(`CREATE VIRTUAL TABLE IF NOT EXISTS %s USING fts5(%s, content='knowledge_targets', content_rowid='rowid', tokenize='%s');
CREATE TRIGGER IF NOT EXISTS %s_ai AFTER INSERT ON knowledge_targets BEGIN INSERT INTO %s(rowid, %s) VALUES (%s); END;
CREATE TRIGGER IF NOT EXISTS %s_ad AFTER DELETE ON knowledge_targets BEGIN INSERT INTO %s(%s, rowid, %s) VALUES ('delete', %s); END;
CREATE TRIGGER IF NOT EXISTS %s_au AFTER UPDATE OF %s ON knowledge_targets BEGIN INSERT INTO %s(%s, rowid, %s) VALUES ('delete', %s); INSERT INTO %s(rowid, %s) VALUES (%s); END;`,
			tbl, ftsCols, tok, pfx, tbl, ftsCols, newVals, pfx, tbl, tbl, ftsCols, oldVals, pfx, ftsCols, tbl, tbl, ftsCols, oldVals, tbl, ftsCols, newVals)
	}
	return `CREATE TABLE IF NOT EXISTS sidera_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS knowledge_roots (root_id TEXT PRIMARY KEY, abs_path TEXT NOT NULL UNIQUE, config_path TEXT NOT NULL DEFAULT '', default_role TEXT NOT NULL DEFAULT 'reference', exclude_paths_json TEXT NOT NULL DEFAULT '[]', role_rules_json TEXT NOT NULL DEFAULT '[]', config_hash TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS knowledge_targets (target_id TEXT PRIMARY KEY, target_key TEXT NOT NULL UNIQUE, root_id TEXT NOT NULL REFERENCES knowledge_roots(root_id) ON DELETE CASCADE, rel_path TEXT NOT NULL, family_key TEXT NOT NULL DEFAULT '', parent_skill_key TEXT NOT NULL DEFAULT '', role TEXT NOT NULL, scope TEXT NOT NULL, title TEXT NOT NULL, summary TEXT NOT NULL, enriched_summary TEXT NOT NULL DEFAULT '', headings_text TEXT NOT NULL DEFAULT '', body_excerpt TEXT NOT NULL DEFAULT '', tags_json TEXT NOT NULL DEFAULT '[]', aliases_json TEXT NOT NULL DEFAULT '[]', knowledge_kind TEXT NOT NULL DEFAULT '', volatility TEXT NOT NULL DEFAULT 'evergreen', canonical_status TEXT NOT NULL DEFAULT 'active', superseded_by TEXT NOT NULL DEFAULT '', raw_canonical_status TEXT NOT NULL DEFAULT '', raw_superseded_by TEXT NOT NULL DEFAULT '', authority_weight REAL NOT NULL DEFAULT 1.0, verified_at TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL, content_changed_at TEXT NOT NULL DEFAULT '', file_mtime_ns INTEGER NOT NULL DEFAULT 0, file_ctime_ns INTEGER NOT NULL DEFAULT 0, file_inode INTEGER NOT NULL DEFAULT 0, file_size INTEGER NOT NULL DEFAULT 0, stat_checked_ns INTEGER NOT NULL DEFAULT 0, backup_sha16 TEXT NOT NULL DEFAULT '', inlink_count INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'active', last_indexed_at TEXT NOT NULL, updated_at TEXT NOT NULL, UNIQUE (root_id, rel_path));
CREATE INDEX IF NOT EXISTS idx_targets_scope_role ON knowledge_targets (scope, role, status);
CREATE INDEX IF NOT EXISTS idx_targets_family ON knowledge_targets (root_id, family_key, status);
CREATE INDEX IF NOT EXISTS idx_targets_parent_skill ON knowledge_targets (parent_skill_key, status);
CREATE TABLE IF NOT EXISTS backup_state (root_id TEXT NOT NULL REFERENCES knowledge_roots(root_id) ON DELETE CASCADE, rel_path TEXT NOT NULL, file_mtime_ns INTEGER NOT NULL DEFAULT 0, file_ctime_ns INTEGER NOT NULL DEFAULT 0, file_inode INTEGER NOT NULL DEFAULT 0, file_size INTEGER NOT NULL DEFAULT 0, stat_checked_ns INTEGER NOT NULL DEFAULT 0, backup_sha16 TEXT NOT NULL DEFAULT '', PRIMARY KEY (root_id, rel_path));
CREATE TABLE IF NOT EXISTS knowledge_links (src_type TEXT NOT NULL, src_key TEXT NOT NULL, dst_key TEXT NOT NULL, link_kind TEXT NOT NULL, PRIMARY KEY (src_type, src_key, dst_key, link_kind));
CREATE INDEX IF NOT EXISTS idx_knowledge_links_dst ON knowledge_links (dst_key);
` + fts("targets_fts", "targets", "unicode61 remove_diacritics 2") + "\n" + fts("targets_fts_trigram", "targets_trigram", "trigram")
}

const dropAllSQL = `DROP TRIGGER IF EXISTS targets_ai; DROP TRIGGER IF EXISTS targets_ad; DROP TRIGGER IF EXISTS targets_au; DROP TRIGGER IF EXISTS targets_trigram_ai; DROP TRIGGER IF EXISTS targets_trigram_ad; DROP TRIGGER IF EXISTS targets_trigram_au; DROP TABLE IF EXISTS targets_fts; DROP TABLE IF EXISTS targets_fts_trigram; DROP TABLE IF EXISTS knowledge_links; DROP TABLE IF EXISTS backup_state; DROP TABLE IF EXISTS knowledge_targets; DROP TABLE IF EXISTS knowledge_roots; DROP TABLE IF EXISTS sidera_meta;`

// Index is Sidera v0.6's local SQLite file index and backup facade.
type Index struct {
	cfg                   config.Config
	canonHome             string
	configHome            string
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

type openMode int

const (
	openRW openMode = iota
	openRebuild
	openRO
)

// Open opens or safely upgrades an owned Sidera v0.6+ cache database.
// Foreign files, unrelated SQLite DBs, home mismatches, newer schemas, and corrupt/transient errors
// are refused without deleting any file.
func Open(ctx context.Context, cfg config.Config) (*Index, error) { return openIndex(ctx, cfg, openRW) }

// OpenForRebuild opens the database allowing explicit drop-and-recreate of a
// corrupted Sidera cache (still refusing foreign files, newer schemas, or another home's cache).
func OpenForRebuild(ctx context.Context, cfg config.Config) (*Index, error) {
	return openIndex(ctx, cfg, openRebuild)
}
func OpenReadOnly(ctx context.Context, cfg config.Config) (*Index, error) {
	return openIndex(ctx, cfg, openRO)
}

// OpenForReadCommand opens the cache strictly read-only when it exists, matches the
// current schema and config (preserving roots across transient FS errors), and all
// accessible roots have been scanned. Otherwise it falls back to Open so recall/catalog
// can upgrade/sync and run a guarded discover before answering.
func OpenForReadCommand(ctx context.Context, cfg config.Config) (*Index, error) {
	roIdx, err := OpenReadOnly(ctx, cfg)
	if err == nil {
		need, nerr := roIdx.needsBootstrapOrRefresh(ctx, cfg.Roots)
		if nerr == nil && !need {
			return roIdx, nil
		}
		_ = roIdx.Close()
		return Open(ctx, cfg)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrOlderSchema) {
		return Open(ctx, cfg)
	}
	return nil, err
}

func isReadableDir(path string) bool {
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	return f.Close() == nil || true
}

func (idx *Index) needsBootstrapOrRefresh(ctx context.Context, cfgRoots []config.RootConfig) (bool, error) {
	if !rootsMatchConfig(ctx, idx.ro, cfgRoots) {
		return true, nil
	}
	roots, err := idx.listRoots(ctx)
	if err != nil {
		return true, err
	}
	for _, r := range roots {
		if readMetaStr(ctx, idx.ro, rootFullScannedMetaPrefix+r.RootID) == "" && isReadableDir(r.Path) {
			return true, nil
		}
	}
	return false, nil
}

type resolvedCfgPaths struct {
	cfg                                   config.Config
	canonHome, configHome, dbPath, bkpDir string
	homeResolveErr                        error
}

func prepareConfigPaths(cfg config.Config, needDBPath bool) (resolvedCfgPaths, error) {
	if err := cfg.Normalize(); err != nil {
		return resolvedCfgPaths{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := cfg.Validate(); err != nil {
		return resolvedCfgPaths{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	p := resolvedCfgPaths{cfg: cfg, configHome: filepath.Clean(cfg.Home), bkpDir: cfg.Backup.Dir}
	if p.canonHome, p.homeResolveErr = fsutil.ResolveRootPath(cfg.Home); p.canonHome == "" {
		p.canonHome = p.configHome
	}
	if rp, _ := fsutil.ResolveRootPath(cfg.Backup.Dir); rp != "" {
		p.bkpDir = rp
	}
	if needDBPath {
		var err error
		if p.dbPath, err = fsutil.ResolveRootPath(cfg.Database); err != nil {
			return p, fmt.Errorf("resolve db path: %w", err)
		}
	}
	return p, nil
}

func newIndex(cfg config.Config, canonHome, configHome, dbPath, backupDir string, rw, ro *sql.DB) *Index {
	return &Index{
		cfg: cfg, canonHome: canonHome, configHome: configHome, dbPath: dbPath, rw: rw, ro: ro,
		backups: &backup.Store{Dir: backupDir, Keep: cfg.Backup.Keep, MaxFileBytes: cfg.Backup.MaxFileBytes},
	}
}

func ownerMatches(recordedHome, recordedCfgHome, canonHome, configHome string, homeResolveErr error) bool {
	return recordedHome != "" && (recordedHome == canonHome || (homeResolveErr != nil && recordedCfgHome != "" && recordedCfgHome == configHome))
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func hasRequiredTables(ctx context.Context, q queryRower) (int, bool) {
	var cnt int
	return cnt, q.QueryRowContext(ctx, requiredTablesSQL).Scan(&cnt) == nil && cnt == requiredTableCount
}

func openVerifiedRO(ctx context.Context, p resolvedCfgPaths, maxOpen, maxIdle int) (*sql.DB, int, error) {
	fi, statErr := os.Stat(p.dbPath)
	if errors.Is(statErr, os.ErrNotExist) || (statErr == nil && fi.Size() == 0) {
		return nil, 0, fmt.Errorf("%w: sidera database %q is not initialized; run 'sidera init' or 'sidera discover'", ErrNotFound, p.dbPath)
	}
	if statErr != nil {
		return nil, 0, fmt.Errorf("stat db %q: %w", p.dbPath, statErr)
	}
	if fi.IsDir() {
		return nil, 0, fmt.Errorf("%w: database path %q is a directory", ErrInvalidInput, p.dbPath)
	}
	ro, err := openPool(ctx, buildDSN(p.dbPath, true), maxOpen, maxIdle)
	if err != nil {
		return nil, 0, fmt.Errorf("open ro sqlite: %w", err)
	}
	uv, verr := verifyExistingDB(ctx, ro, p.dbPath, p.canonHome, p.configHome, p.homeResolveErr)
	if verr != nil {
		_ = ro.Close()
		return nil, 0, verr
	}
	return ro, uv, nil
}

func openIndex(ctx context.Context, cfg config.Config, mode openMode) (*Index, error) {
	p, err := prepareConfigPaths(cfg, true)
	if err != nil {
		return nil, err
	}
	if err := fsutil.CheckLocalDisk(p.dbPath); err != nil {
		return nil, err
	}
	if mode == openRO {
		ro, uv, err := openVerifiedRO(ctx, p, 4, 2)
		if err != nil {
			return nil, err
		}
		if uv < schemaVersion {
			_ = ro.Close()
			return nil, fmt.Errorf("%w: database %q has older schema version %d (expected %d); run 'sidera discover' to upgrade", ErrOlderSchema, p.dbPath, uv, schemaVersion)
		}
		if cnt, ok := hasRequiredTables(ctx, ro); !ok {
			_ = ro.Close()
			return nil, fmt.Errorf("sidera cache %q failed table check (tables=%d); run 'sidera discover --rebuild', move it aside, or set database: to a new path", p.dbPath, cnt)
		}
		return newIndex(p.cfg, p.canonHome, p.configHome, p.dbPath, p.bkpDir, nil, ro), nil
	}
	fi, statErr := os.Stat(p.dbPath)
	if statErr == nil && fi.IsDir() {
		return nil, fmt.Errorf("%w: database path %q is a directory", ErrInvalidInput, p.dbPath)
	}
	if err := fsutil.EnsureDir(filepath.Dir(p.dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	if mode == openRW && statErr == nil && fi.Size() > 0 {
		if idx, ok := tryFastOpenRO(ctx, p.cfg, p.canonHome, p.configHome, p.homeResolveErr, p.dbPath, p.bkpDir); ok {
			return idx, nil
		}
	}
	unlock, err := fsutil.AcquireFileLock(ctx, p.dbPath+".lock")
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()
	rw, err := openAndEnsureSchema(ctx, p.dbPath, p.canonHome, p.configHome, p.homeResolveErr, mode == openRebuild)
	if err != nil {
		return nil, err
	}
	ro, err := openPool(ctx, buildDSN(p.dbPath, true), 4, 2)
	if err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("open ro sqlite: %w", err)
	}
	idx := newIndex(p.cfg, p.canonHome, p.configHome, p.dbPath, p.bkpDir, rw, ro)
	if err := idx.syncConfigRoots(ctx); err != nil {
		_ = idx.Close()
		return nil, err
	}
	return idx, nil
}

func tryFastOpenRO(ctx context.Context, cfg config.Config, canonHome, configHome string, homeResolveErr error, dbPath, backupDir string) (*Index, bool) {
	ro, err := openPool(ctx, buildDSN(dbPath, true), 4, 2)
	if err != nil {
		return nil, false
	}
	uv, verr := verifyExistingDB(ctx, ro, dbPath, canonHome, configHome, homeResolveErr)
	var jm string
	_, tablesOK := hasRequiredTables(ctx, ro)
	if verr != nil || uv != schemaVersion || !tablesOK ||
		ro.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm) != nil || !strings.EqualFold(strings.TrimSpace(jm), "wal") ||
		!rootsMatchConfig(ctx, ro, cfg.Roots) {
		_ = ro.Close()
		return nil, false
	}
	rw, err := openPool(ctx, buildDSN(dbPath, false), 1, 1)
	if err != nil {
		_ = ro.Close()
		return nil, false
	}
	return newIndex(cfg, canonHome, configHome, dbPath, backupDir, rw, ro), true
}

type rootResolution struct {
	cfg                          config.RootConfig
	configPath, absPath, cfgHash string
	resolveErr                   error
}

func resolveConfiguredRoot(r config.RootConfig) rootResolution {
	cfgPath := filepath.Clean(r.Path)
	resolved, err := fsutil.ResolveRootPath(r.Path)
	if resolved == "" {
		resolved = cfgPath
	}
	return rootResolution{cfg: r, configPath: cfgPath, absPath: resolved, cfgHash: rootConfigHash(r), resolveErr: err}
}

// shouldPreserveRootAbs reports whether a DB root's existing abs_path should be kept
// because resolving the configured path hit a transient FS error or unmounted target.
func shouldPreserveRootAbs(dbAbs, dbCfgPath string, dr rootResolution) bool {
	if dr.resolveErr != nil {
		return true
	}
	if dbAbs != dr.absPath && dbCfgPath == dr.configPath {
		_, serr := os.Stat(dr.absPath)
		return serr != nil
	}
	return false
}

func rootsMatchConfig(ctx context.Context, db *sql.DB, cfgRoots []config.RootConfig) bool {
	dbRoots, err := listRootsQ(ctx, db)
	if err != nil || len(dbRoots) != len(cfgRoots) {
		return false
	}
	have := make(map[string]Root, len(dbRoots))
	for _, r := range dbRoots {
		have[r.RootID] = r
	}
	for _, r := range cfgRoots {
		got, ok := have[r.ID]
		rr := resolveConfiguredRoot(r)
		if !ok || got.configHash != rr.cfgHash {
			return false
		}
		if shouldPreserveRootAbs(got.Path, got.configPath, rr) {
			if rr.resolveErr != nil && got.configPath != rr.configPath && got.Path != rr.absPath {
				return false
			}
			continue
		}
		if got.Path != rr.absPath || got.configPath != rr.configPath {
			return false
		}
	}
	return true
}

func buildDSN(dbPath string, readOnly bool) string {
	q := url.Values{"_pragma": {"busy_timeout(15000)", "foreign_keys(ON)", "synchronous(NORMAL)"}, "_txlock": {"immediate"}}
	if readOnly {
		q = url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(10000)", "query_only(ON)"}}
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

func applySchemaTx(ctx context.Context, rw *sql.DB, canonHome, configHome string, dropFirst bool) error {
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
	for _, kv := range [][2]string{{metaHomeKey, canonHome}, {metaConfigHomeKey, configHome}, {metaScanGenKey, fmt.Sprintf("%d", time.Now().UnixNano())}} {
		if err := upsertMetaTx(ctx, tx, kv[0], kv[1]); err != nil {
			return fmt.Errorf("record %s in meta: %w", kv[0], err)
		}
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

func verifyExistingDB(ctx context.Context, db *sql.DB, dbPath, canonHome, configHome string, homeResolveErr error) (int, error) {
	var appID, uv int
	if err := db.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID); err != nil {
		return 0, fmt.Errorf("cannot inspect database %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err != nil {
		return 0, fmt.Errorf("cannot read schema version of %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if appID != sideraAppID {
		var legacyMeta int
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sidera_meta'`).Scan(&legacyMeta)
		if appID == 0 && legacyMeta == 1 && uv > 0 && uv < 600 {
			return 0, fmt.Errorf("database %q appears to be a legacy v0.5 sidera database (user_version=%d); v0.6.0 does not migrate v0.5 data — move it aside or set database: to a new path (see %s)", dbPath, uv, config.MigrationDocHintPath)
		}
		return 0, fmt.Errorf("refusing to touch non-sidera database %q (application_id=0x%08x, user_version=%d); move it aside or set database: to a dedicated cache path", dbPath, uint32(appID), uv)
	}
	var recordedHome string
	if err := db.QueryRowContext(ctx, `SELECT value FROM sidera_meta WHERE key = ?`, metaHomeKey).Scan(&recordedHome); err != nil || recordedHome == "" {
		return 0, fmt.Errorf("cannot verify owner of sidera database %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if !ownerMatches(recordedHome, readMetaStr(ctx, db, metaConfigHomeKey), canonHome, configHome, homeResolveErr) {
		return 0, fmt.Errorf("database %q belongs to sidera home %q, not %q; move it aside or set database: to a distinct path", dbPath, recordedHome, canonHome)
	}
	if uv > schemaVersion {
		return 0, fmt.Errorf("database %q has newer schema version %d (this sidera binary supports %d); upgrade sidera or set database: to a distinct path", dbPath, uv, schemaVersion)
	}
	return uv, nil
}

func rebuildSchemaAndVerify(ctx context.Context, rw *sql.DB, dbPath, canonHome, configHome string, verifyQC bool) error {
	if err := applySchemaTx(ctx, rw, canonHome, configHome, true); err != nil {
		return fmt.Errorf("rebuild sidera cache %q in place (%v); move it aside or set database: to a new path", dbPath, err)
	}
	if verifyQC {
		var qcAfter string
		if err := rw.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qcAfter); err != nil || qcAfter != "ok" {
			return fmt.Errorf("rebuilt sidera cache %q failed quick_check (%q, %v); move it aside or set database: to a new path", dbPath, qcAfter, err)
		}
	}
	return nil
}

func openAndEnsureSchema(ctx context.Context, dbPath, canonHome, configHome string, homeResolveErr error, allowRebuild bool) (*sql.DB, error) {
	fi, statErr := os.Stat(dbPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("stat db %q: %w", dbPath, statErr)
	}
	rw, err := openPool(ctx, buildDSN(dbPath, false), 1, 1)
	if err != nil {
		return nil, fmt.Errorf("cannot open database %q (%v); move it aside or set database: to a new path", dbPath, err)
	}
	fail := func(err error) (*sql.DB, error) { _ = rw.Close(); return nil, err }
	if errors.Is(statErr, os.ErrNotExist) || fi.Size() == 0 {
		if err := applySchemaTx(ctx, rw, canonHome, configHome, false); err != nil {
			return fail(err)
		}
		return rw, nil
	}
	uv, verr := verifyExistingDB(ctx, rw, dbPath, canonHome, configHome, homeResolveErr)
	if verr != nil {
		return fail(verr)
	}
	if uv < schemaVersion {
		if err := rebuildSchemaAndVerify(ctx, rw, dbPath, canonHome, configHome, false); err != nil {
			return fail(err)
		}
		return rw, nil
	}
	tblCnt, tablesOK := hasRequiredTables(ctx, rw)
	broken := !tablesOK
	if allowRebuild && !broken {
		var qc string
		broken = rw.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qc) != nil || qc != "ok"
	}
	if broken {
		if allowRebuild {
			if err := rebuildSchemaAndVerify(ctx, rw, dbPath, canonHome, configHome, true); err != nil {
				return fail(err)
			}
			return rw, nil
		}
		return fail(fmt.Errorf("sidera cache %q failed table check (tables=%d); run 'sidera discover --rebuild', move it aside, or set database: to a new path", dbPath, tblCnt))
	}
	var curJM string
	if rw.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&curJM) != nil || !strings.EqualFold(strings.TrimSpace(curJM), "wal") {
		if err := enforceWAL(ctx, rw); err != nil {
			return fail(err)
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
func (idx *Index) isScanActive() bool { return fsutil.IsFileLockHeld(idx.dbPath + ".scan.lock") }
func (idx *Index) lstat(path string) (os.FileInfo, error) {
	if idx.lstatFn != nil {
		return idx.lstatFn(path)
	}
	return os.Lstat(path)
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

	desired := make(map[string]rootResolution, len(idx.cfg.Roots))
	desiredList := make([]rootResolution, 0, len(idx.cfg.Roots))
	for _, r := range idx.cfg.Roots {
		dr := resolveConfiguredRoot(r)
		desired[r.ID] = dr
		desiredList = append(desiredList, dr)
	}

	// Delete removed or genuinely path-changed roots FIRST so renames and swaps never hit UNIQUE(abs_path).
	// On transient FS errors (resolveErr != nil, or unchanged config_path with inaccessible target),
	// preserve the existing abs_path and never delete targets.
	rows, err := tx.QueryContext(ctx, `SELECT root_id, abs_path, config_path, config_hash FROM knowledge_roots`)
	if err != nil {
		return err
	}
	existingHash := make(map[string]string)
	preserveAbs := make(map[string]string)
	var toDelete []string
	for rows.Next() {
		var id, absP, cfgP, h string
		if rows.Scan(&id, &absP, &cfgP, &h) == nil {
			dr, ok := desired[id]
			switch {
			case !ok:
				toDelete = append(toDelete, id)
			case shouldPreserveRootAbs(absP, cfgP, dr):
				preserveAbs[id], existingHash[id] = absP, h
			case absP != dr.absPath:
				toDelete = append(toDelete, id)
			default:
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
		if _, err := tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key IN (?, ?)`, rootFullScannedMetaPrefix+rid, metaLastVerifyPrefix+rid); err != nil {
			return err
		}
	}

	nowStr := idx.nowRFC3339()
	for _, dr := range desiredList {
		useAbs := dr.absPath
		if kept, ok := preserveAbs[dr.cfg.ID]; ok {
			useAbs = kept
		}
		if _, existed := existingHash[dr.cfg.ID]; !existed {
			invalidateGraph = true
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_roots (root_id, abs_path, config_path, default_role, exclude_paths_json, role_rules_json, config_hash, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 'active', ?, ?) ON CONFLICT(root_id) DO UPDATE SET abs_path=excluded.abs_path, config_path=excluded.config_path, default_role=excluded.default_role, exclude_paths_json=excluded.exclude_paths_json, role_rules_json=excluded.role_rules_json, config_hash=excluded.config_hash, status='active', updated_at=excluded.updated_at`,
			dr.cfg.ID, useAbs, dr.configPath, dr.cfg.DefaultRole, marshalJSONString(cleanExcludeList(dr.cfg.Exclude), "[]"), marshalJSONString(dr.cfg.RoleRules, "[]"), dr.cfgHash, nowStr, nowStr); err != nil {
			return fmt.Errorf("upsert root %q: %w", dr.cfg.ID, err)
		}
		if prevH, existed := existingHash[dr.cfg.ID]; existed && prevH != dr.cfgHash {
			invalidateGraph = true
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_targets SET file_mtime_ns = 0, file_ctime_ns = 0, file_inode = 0, stat_checked_ns = 0 WHERE root_id = ?`, dr.cfg.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM sidera_meta WHERE key = ?`, rootFullScannedMetaPrefix+dr.cfg.ID); err != nil {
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

func upsertMetaTx(ctx context.Context, tx *sql.Tx, k, v string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO sidera_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v)
	return err
}

func readMetaStr(ctx context.Context, q queryRower, key string) string {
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
	return runDoctor(ctx, idx.cfg, idx.dbPath, idx.backups, idx.ro)
}

// DoctorFromConfig checks config, roots, backup store, and SQLite health strictly read-only
// without creating or mutating the database, handling absent or older-schema caches cleanly.
func DoctorFromConfig(ctx context.Context, cfg config.Config) (DoctorResult, error) {
	p, err := prepareConfigPaths(cfg, true)
	if err != nil {
		return DoctorResult{}, err
	}
	store := &backup.Store{Dir: p.bkpDir, Keep: p.cfg.Backup.Keep, MaxFileBytes: p.cfg.Backup.MaxFileBytes}
	ro, uv, err := openVerifiedRO(ctx, p, 1, 1)
	if errors.Is(err, ErrNotFound) {
		res, _ := runDoctor(ctx, p.cfg, p.dbPath, store, nil)
		res.Warnings = append(res.Warnings, fmt.Sprintf("database %s is not initialized yet; run 'sidera discover'", p.dbPath))
		return res, nil
	}
	if err != nil {
		return DoctorResult{}, err
	}
	defer ro.Close()
	res, err := runDoctor(ctx, p.cfg, p.dbPath, store, ro)
	if err != nil {
		return res, err
	}
	if uv < schemaVersion {
		res.Warnings = append(res.Warnings, fmt.Sprintf("database %s has older schema version %d (expected %d); run 'sidera discover' to upgrade", p.dbPath, uv, schemaVersion))
	} else if cnt, ok := hasRequiredTables(ctx, ro); !ok {
		res.Warnings = append(res.Warnings, fmt.Sprintf("sidera cache %s failed table check (tables=%d); run 'sidera discover --rebuild'", p.dbPath, cnt))
	}
	return res, nil
}

func runDoctor(ctx context.Context, cfg config.Config, dbPath string, store *backup.Store, ro *sql.DB) (DoctorResult, error) {
	res := DoctorResult{Home: cfg.Home, ConfigPath: cfg.LoadedFrom, DatabasePath: dbPath, BackupDir: cfg.Backup.Dir}
	if ro != nil {
		if err := ro.QueryRowContext(ctx, `SELECT sqlite_version()`).Scan(&res.SQLiteVersion); err != nil {
			return res, err
		}
		var fts, tri int
		var qc string
		_ = ro.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&res.SchemaVersion)
		_ = ro.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&res.JournalMode)
		res.FTS5Ready = ro.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='targets_fts'`).Scan(&fts) == nil && fts == 1
		res.TrigramReady = ro.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='targets_fts_trigram'`).Scan(&tri) == nil && tri == 1
		res.IntegrityOK = ro.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qc) == nil && qc == "ok"
		_ = ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_roots WHERE status='active'`).Scan(&res.RootCount)
		_ = ro.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets t JOIN knowledge_roots r ON r.root_id=t.root_id WHERE t.status='active' AND r.status='active'`).Scan(&res.TargetCount)
	}
	isNet, _ := fsutil.IsNetworkFS(dbPath)
	res.LocalDiskOK = !isNet
	if cfg.Backup.Keep > 0 && store != nil {
		if err := store.CheckWritable(); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("backup dir (%s) not writable: %v", cfg.Backup.Dir, err))
		} else {
			res.BackupWritable = true
		}
	}
	checkDir := func(label, p string) {
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s (%s) is missing or not a directory", label, p))
		}
	}
	checkDir("home", cfg.Home)
	for _, r := range cfg.Roots {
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
