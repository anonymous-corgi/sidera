package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/anonymous-corgi/sidera/internal/fsutil"
)

const currentSchemaVersion = 6

const coreSchemaSQL = `
CREATE TABLE IF NOT EXISTS sidera_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS knowledge_roots (
    root_id            TEXT PRIMARY KEY,
    abs_path           TEXT NOT NULL UNIQUE,
    access_mode        TEXT NOT NULL CHECK (access_mode IN ('scan_only', 'write_target', 'read_write')),
    default_role       TEXT NOT NULL DEFAULT 'reference' CHECK (default_role IN ('skill', 'rule', 'knowledge', 'memory', 'domain', 'reference', 'custom')),
    promotion_policy   TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'quorum', 'guardian')),
    policy_file        TEXT NOT NULL DEFAULT '',
    exclude_paths_json TEXT NOT NULL DEFAULT '[]',
    role_rules_json    TEXT NOT NULL DEFAULT '[]',
    origin             TEXT NOT NULL CHECK (origin IN ('config', 'presaturate', 'runtime')),
    status             TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS knowledge_targets (
    target_id          TEXT PRIMARY KEY,
    target_key         TEXT NOT NULL UNIQUE,
    root_id            TEXT NOT NULL REFERENCES knowledge_roots(root_id) ON DELETE CASCADE,
    rel_path           TEXT NOT NULL,
    family_key         TEXT NOT NULL DEFAULT '',
    parent_skill_key   TEXT NOT NULL DEFAULT '',
    role               TEXT NOT NULL CHECK (role IN ('skill', 'rule', 'knowledge', 'memory', 'domain', 'reference', 'custom')),
    scope              TEXT NOT NULL,
    title              TEXT NOT NULL,
    summary            TEXT NOT NULL,
    enriched_summary   TEXT NOT NULL DEFAULT '',
    headings_text      TEXT NOT NULL DEFAULT '',
    body_excerpt       TEXT NOT NULL DEFAULT '',
    tags_json          TEXT NOT NULL DEFAULT '[]',
    aliases_json       TEXT NOT NULL DEFAULT '[]',
    knowledge_kind     TEXT NOT NULL DEFAULT '' CHECK (knowledge_kind IN ('', 'fact_sheet', 'ledger', 'design', 'note')),
    volatility         TEXT NOT NULL DEFAULT 'evergreen' CHECK (volatility IN ('evergreen', 'stateful')),
    canonical_status   TEXT NOT NULL DEFAULT 'active' CHECK (canonical_status IN ('canonical', 'active', 'draft', 'superseded_heuristic', 'superseded', 'archived')),
    superseded_by      TEXT NOT NULL DEFAULT '',
    authority_weight   REAL NOT NULL DEFAULT 1.0 CHECK (authority_weight >= 0.5 AND authority_weight <= 2.0),
    verified_at        TEXT NOT NULL DEFAULT '',
    enriched_hash      TEXT NOT NULL DEFAULT '',
    content_hash       TEXT NOT NULL,
    content_changed_at TEXT NOT NULL DEFAULT '',
    inlink_count       INTEGER NOT NULL DEFAULT 0 CHECK (inlink_count >= 0),
    promotion_policy   TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'quorum', 'guardian')),
    status             TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'missing', 'ignored')),
    last_indexed_at    TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    UNIQUE (root_id, rel_path)
);

CREATE INDEX IF NOT EXISTS idx_targets_scope_role ON knowledge_targets (scope, role, status);
CREATE INDEX IF NOT EXISTS idx_targets_family ON knowledge_targets (root_id, family_key, status);
CREATE INDEX IF NOT EXISTS idx_targets_parent_skill ON knowledge_targets (parent_skill_key, status);

CREATE TABLE IF NOT EXISTS knowledge_links (
    src_type  TEXT NOT NULL CHECK (src_type IN ('target', 'memory')),
    src_key   TEXT NOT NULL,
    dst_key   TEXT NOT NULL,
    link_kind TEXT NOT NULL CHECK (link_kind IN ('md_link', 'path_mention', 'source_ref')),
    PRIMARY KEY (src_type, src_key, dst_key, link_kind)
);

CREATE INDEX IF NOT EXISTS idx_knowledge_links_dst ON knowledge_links (dst_key);

CREATE TABLE IF NOT EXISTS target_stats (
    target_key       TEXT PRIMARY KEY,
    impression_count INTEGER NOT NULL DEFAULT 0 CHECK (impression_count >= 0),
    adoption_count   INTEGER NOT NULL DEFAULT 0 CHECK (adoption_count >= 0),
    negative_count   INTEGER NOT NULL DEFAULT 0 CHECK (negative_count >= 0),
    last_recalled_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS target_feedback_events (
    target_key   TEXT NOT NULL,
    actor        TEXT NOT NULL,
    signal       TEXT NOT NULL CHECK (signal IN ('adopted', 'verified', 'misleading')),
    content_hash TEXT NOT NULL DEFAULT '',
    day_utc      TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    cleared_at   TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (target_key, actor, signal, day_utc)
);

CREATE INDEX IF NOT EXISTS idx_target_feedback_key ON target_feedback_events (target_key, signal, cleared_at);

CREATE TABLE IF NOT EXISTS diagnose_dismissals (
    kind       TEXT NOT NULL,
    item_key   TEXT NOT NULL,
    seen_value TEXT NOT NULL DEFAULT '',
    reason     TEXT NOT NULL DEFAULT '',
    actor      TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    PRIMARY KEY (kind, item_key)
);

CREATE TABLE IF NOT EXISTS recall_logs (
    log_id          TEXT PRIMARY KEY,
    query           TEXT NOT NULL,
    query_hash      TEXT NOT NULL,
    scope           TEXT NOT NULL DEFAULT '',
    layers_json     TEXT NOT NULL DEFAULT '[]',
    memory_hits     INTEGER NOT NULL DEFAULT 0,
    target_hits     INTEGER NOT NULL DEFAULT 0,
    source_hits     INTEGER NOT NULL DEFAULT 0,
    top_target_keys TEXT NOT NULL DEFAULT '[]',
    top_memory_ids  TEXT NOT NULL DEFAULT '[]',
    top_score       REAL NOT NULL DEFAULT 0.0,
    actor           TEXT NOT NULL DEFAULT '',
    day_utc         TEXT NOT NULL,
    created_at      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_recall_logs_created ON recall_logs (created_at);
CREATE INDEX IF NOT EXISTS idx_recall_logs_query ON recall_logs (query_hash, created_at);

CREATE TABLE IF NOT EXISTS recall_impressions (
    target_key TEXT NOT NULL,
    actor      TEXT NOT NULL,
    query_hash TEXT NOT NULL,
    day_utc    TEXT NOT NULL,
    PRIMARY KEY (target_key, actor, query_hash, day_utc)
);

CREATE INDEX IF NOT EXISTS idx_recall_impressions_day ON recall_impressions (day_utc);

CREATE TABLE IF NOT EXISTS source_registry (
    source_id          TEXT PRIMARY KEY,
    scope              TEXT NOT NULL,
    kind               TEXT NOT NULL CHECK (kind IN ('sqlite', 'n8n_table', 'csv', 'json', 'markdown_table', 'http_api', 'custom')),
    provider           TEXT NOT NULL DEFAULT 'agent',
    location           TEXT NOT NULL,
    description        TEXT NOT NULL,
    when_to_use        TEXT NOT NULL,
    field_spec_json    TEXT NOT NULL DEFAULT '{}',
    access_hint        TEXT NOT NULL DEFAULT '',
    meta_json          TEXT NOT NULL DEFAULT '{}',
    status             TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'dormant', 'retired')),
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    last_referenced_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_sources_scope_status ON source_registry (scope, status);

CREATE TABLE IF NOT EXISTS memories (
    id              TEXT PRIMARY KEY,
    scope           TEXT NOT NULL,
    source_id       TEXT REFERENCES source_registry(source_id) ON DELETE SET NULL,
    memory_type     TEXT NOT NULL CHECK (memory_type IN ('episodic', 'semantic', 'procedural_candidate')),
    title           TEXT NOT NULL,
    summary         TEXT NOT NULL,
    tags_json       TEXT NOT NULL DEFAULT '[]',
    entities_json   TEXT NOT NULL DEFAULT '[]',
    payload_jsonb   BLOB NOT NULL,
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('candidate', 'active', 'promoted', 'superseded', 'archived')),
    pinned          INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
    confidence      REAL NOT NULL DEFAULT 0.7 CHECK (confidence >= 0.0 AND confidence <= 1.0),
    hit_count       INTEGER NOT NULL DEFAULT 1 CHECK (hit_count >= 0),
    override_count  INTEGER NOT NULL DEFAULT 0 CHECK (override_count >= 0),
    valid_from      TEXT NOT NULL,
    valid_until     TEXT,
    superseded_by   TEXT REFERENCES memories(id) ON DELETE SET NULL,
    source_ref      TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL,
    last_used_at    TEXT NOT NULL,
    expires_at      TEXT
);

CREATE INDEX IF NOT EXISTS idx_memories_scope_status ON memories (scope, status);
CREATE INDEX IF NOT EXISTS idx_memories_status_last_used ON memories (status, last_used_at);
CREATE INDEX IF NOT EXISTS idx_memories_source_status ON memories (source_id, status);
CREATE INDEX IF NOT EXISTS idx_memories_expires ON memories (status, expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS proposals (
    proposal_id       TEXT PRIMARY KEY,
    kind              TEXT NOT NULL CHECK (kind IN ('promote_to_target', 'merge_memories', 'retire_source', 'flag_suspect', 'file_patch', 'custom')),
    change_kind       TEXT NOT NULL DEFAULT '' CHECK (change_kind IN ('', 'add', 'modify', 'delete')),
    risk_class        TEXT NOT NULL DEFAULT '',
    scope             TEXT NOT NULL,
    target_ref        TEXT NOT NULL,
    target_path       TEXT NOT NULL DEFAULT '',
    base_sha          TEXT NOT NULL DEFAULT '',
    patch_rev         INTEGER NOT NULL DEFAULT 1 CHECK (patch_rev >= 1),
    patch_sha         TEXT NOT NULL DEFAULT '',
    signature         TEXT NOT NULL DEFAULT '',
    summary           TEXT NOT NULL,
    rationale         TEXT NOT NULL,
    payload_json      TEXT NOT NULL DEFAULT '{}',
    evidence_ids_json TEXT NOT NULL DEFAULT '[]',
    discussion_json   TEXT NOT NULL DEFAULT '[]',
    snapshot_id       TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'applied', 'contested', 'reverted')),
    created_by        TEXT NOT NULL DEFAULT '',
    revised_by        TEXT NOT NULL DEFAULT '',
    authors_json      TEXT NOT NULL DEFAULT '[]',
    approved_patch_rev INTEGER NOT NULL DEFAULT 0,
    approved_patch_sha TEXT NOT NULL DEFAULT '',
    approved_by       TEXT NOT NULL DEFAULT '',
    applied_by        TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL,
    last_evidence_at  TEXT,
    resolved_at       TEXT,
    resolved_by       TEXT,
    resolution_note   TEXT
);

CREATE INDEX IF NOT EXISTS idx_proposals_status_kind ON proposals (status, kind, created_at);
CREATE INDEX IF NOT EXISTS idx_proposals_target_path ON proposals (target_path, status);

CREATE TABLE IF NOT EXISTS proposal_evidence (
    evidence_id    TEXT PRIMARY KEY,
    proposal_id    TEXT NOT NULL REFERENCES proposals(proposal_id) ON DELETE CASCADE,
    kind           TEXT NOT NULL CHECK (kind IN ('hit', 'verified', 'failed', 'objection')),
    patch_rev      INTEGER NOT NULL DEFAULT 1 CHECK (patch_rev >= 1),
    patch_sha      TEXT NOT NULL DEFAULT '',
    root_conv_id   TEXT NOT NULL,
    task_id        TEXT NOT NULL,
    task_type      TEXT NOT NULL DEFAULT '',
    identity       TEXT NOT NULL DEFAULT '',
    objection_type TEXT NOT NULL DEFAULT '' CHECK (objection_type IN ('', 'wrong', 'narrower', 'conflicts', 'outdated')),
    note           TEXT NOT NULL DEFAULT '',
    source_file    TEXT NOT NULL DEFAULT '',
    created_at     TEXT NOT NULL,
    UNIQUE (proposal_id, patch_rev, root_conv_id, task_id, kind)
);

CREATE INDEX IF NOT EXISTS idx_evidence_proposal ON proposal_evidence (proposal_id, kind, patch_rev);

CREATE TABLE IF NOT EXISTS file_snapshots (
    snapshot_id TEXT PRIMARY KEY,
    proposal_id TEXT NOT NULL REFERENCES proposals(proposal_id) ON DELETE CASCADE,
    root_id     TEXT NOT NULL,
    rel_path    TEXT NOT NULL,
    existed     INTEGER NOT NULL CHECK (existed IN (0, 1)),
    pre_sha     TEXT NOT NULL DEFAULT '',
    post_sha    TEXT NOT NULL DEFAULT '',
    pre_content BLOB NOT NULL,
    created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_snapshots_proposal ON file_snapshots (proposal_id);

CREATE TABLE IF NOT EXISTS audit_events (
    event_id    TEXT PRIMARY KEY,
    event_type  TEXT NOT NULL,
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    actor       TEXT NOT NULL,
    before_json TEXT,
    after_json  TEXT,
    created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_audit_entity ON audit_events (entity_type, entity_id, created_at);

-- Primary FTS5 unicode61 indexes across memories, targets, and external sources.
CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
    title,
    summary,
    tags_json,
    entities_json,
    content='memories',
    content_rowid='rowid',
    tokenize='unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
    INSERT INTO memories_fts(rowid, title, summary, tags_json, entities_json)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.entities_json);
END;

CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
    INSERT INTO memories_fts(memories_fts, rowid, title, summary, tags_json, entities_json)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.entities_json);
END;

CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE OF title, summary, tags_json, entities_json ON memories BEGIN
    INSERT INTO memories_fts(memories_fts, rowid, title, summary, tags_json, entities_json)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.entities_json);
    INSERT INTO memories_fts(rowid, title, summary, tags_json, entities_json)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.entities_json);
END;

CREATE VIRTUAL TABLE IF NOT EXISTS targets_fts USING fts5(
    title,
    aliases_json,
    tags_json,
    headings_text,
    enriched_summary,
    summary,
    body_excerpt,
    rel_path,
    role,
    content='knowledge_targets',
    content_rowid='rowid',
    tokenize='unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS targets_ai AFTER INSERT ON knowledge_targets BEGIN
    INSERT INTO targets_fts(rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES (new.rowid, new.title, new.aliases_json, new.tags_json, new.headings_text, new.enriched_summary, new.summary, new.body_excerpt, new.rel_path, new.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_ad AFTER DELETE ON knowledge_targets BEGIN
    INSERT INTO targets_fts(targets_fts, rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.aliases_json, old.tags_json, old.headings_text, old.enriched_summary, old.summary, old.body_excerpt, old.rel_path, old.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_au AFTER UPDATE OF title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role ON knowledge_targets BEGIN
    INSERT INTO targets_fts(targets_fts, rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.aliases_json, old.tags_json, old.headings_text, old.enriched_summary, old.summary, old.body_excerpt, old.rel_path, old.role);
    INSERT INTO targets_fts(rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES (new.rowid, new.title, new.aliases_json, new.tags_json, new.headings_text, new.enriched_summary, new.summary, new.body_excerpt, new.rel_path, new.role);
END;

CREATE VIRTUAL TABLE IF NOT EXISTS sources_fts USING fts5(
    source_id,
    description,
    when_to_use,
    field_spec_json,
    location,
    content='source_registry',
    content_rowid='rowid',
    tokenize='unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS sources_ai AFTER INSERT ON source_registry BEGIN
    INSERT INTO sources_fts(rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES (new.rowid, new.source_id, new.description, new.when_to_use, new.field_spec_json, new.location);
END;

CREATE TRIGGER IF NOT EXISTS sources_ad AFTER DELETE ON source_registry BEGIN
    INSERT INTO sources_fts(sources_fts, rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES ('delete', old.rowid, old.source_id, old.description, old.when_to_use, old.field_spec_json, old.location);
END;

CREATE TRIGGER IF NOT EXISTS sources_au AFTER UPDATE OF source_id, description, when_to_use, field_spec_json, location ON source_registry BEGIN
    INSERT INTO sources_fts(sources_fts, rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES ('delete', old.rowid, old.source_id, old.description, old.when_to_use, old.field_spec_json, old.location);
    INSERT INTO sources_fts(rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES (new.rowid, new.source_id, new.description, new.when_to_use, new.field_spec_json, new.location);
END;
`

const trigramSchemaSQL = `
CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts_trigram USING fts5(
    title,
    summary,
    tags_json,
    entities_json,
    content='memories',
    content_rowid='rowid',
    tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS memories_trigram_ai AFTER INSERT ON memories BEGIN
    INSERT INTO memories_fts_trigram(rowid, title, summary, tags_json, entities_json)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.entities_json);
END;

CREATE TRIGGER IF NOT EXISTS memories_trigram_ad AFTER DELETE ON memories BEGIN
    INSERT INTO memories_fts_trigram(memories_fts_trigram, rowid, title, summary, tags_json, entities_json)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.entities_json);
END;

CREATE TRIGGER IF NOT EXISTS memories_trigram_au AFTER UPDATE OF title, summary, tags_json, entities_json ON memories BEGIN
    INSERT INTO memories_fts_trigram(memories_fts_trigram, rowid, title, summary, tags_json, entities_json)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.entities_json);
    INSERT INTO memories_fts_trigram(rowid, title, summary, tags_json, entities_json)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.entities_json);
END;

CREATE VIRTUAL TABLE IF NOT EXISTS targets_fts_trigram USING fts5(
    title,
    aliases_json,
    tags_json,
    headings_text,
    enriched_summary,
    summary,
    body_excerpt,
    rel_path,
    role,
    content='knowledge_targets',
    content_rowid='rowid',
    tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS targets_trigram_ai AFTER INSERT ON knowledge_targets BEGIN
    INSERT INTO targets_fts_trigram(rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES (new.rowid, new.title, new.aliases_json, new.tags_json, new.headings_text, new.enriched_summary, new.summary, new.body_excerpt, new.rel_path, new.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_trigram_ad AFTER DELETE ON knowledge_targets BEGIN
    INSERT INTO targets_fts_trigram(targets_fts_trigram, rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.aliases_json, old.tags_json, old.headings_text, old.enriched_summary, old.summary, old.body_excerpt, old.rel_path, old.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_trigram_au AFTER UPDATE OF title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role ON knowledge_targets BEGIN
    INSERT INTO targets_fts_trigram(targets_fts_trigram, rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.aliases_json, old.tags_json, old.headings_text, old.enriched_summary, old.summary, old.body_excerpt, old.rel_path, old.role);
    INSERT INTO targets_fts_trigram(rowid, title, aliases_json, tags_json, headings_text, enriched_summary, summary, body_excerpt, rel_path, role)
    VALUES (new.rowid, new.title, new.aliases_json, new.tags_json, new.headings_text, new.enriched_summary, new.summary, new.body_excerpt, new.rel_path, new.role);
END;

CREATE VIRTUAL TABLE IF NOT EXISTS sources_fts_trigram USING fts5(
    source_id,
    description,
    when_to_use,
    field_spec_json,
    location,
    content='source_registry',
    content_rowid='rowid',
    tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS sources_trigram_ai AFTER INSERT ON source_registry BEGIN
    INSERT INTO sources_fts_trigram(rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES (new.rowid, new.source_id, new.description, new.when_to_use, new.field_spec_json, new.location);
END;

CREATE TRIGGER IF NOT EXISTS sources_trigram_ad AFTER DELETE ON source_registry BEGIN
    INSERT INTO sources_fts_trigram(sources_fts_trigram, rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES ('delete', old.rowid, old.source_id, old.description, old.when_to_use, old.field_spec_json, old.location);
END;

CREATE TRIGGER IF NOT EXISTS sources_trigram_au AFTER UPDATE OF source_id, description, when_to_use, field_spec_json, location ON source_registry BEGIN
    INSERT INTO sources_fts_trigram(sources_fts_trigram, rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES ('delete', old.rowid, old.source_id, old.description, old.when_to_use, old.field_spec_json, old.location);
    INSERT INTO sources_fts_trigram(rowid, source_id, description, when_to_use, field_spec_json, location)
    VALUES (new.rowid, new.source_id, new.description, new.when_to_use, new.field_spec_json, new.location);
END;
`

// Migrate applies the idempotent v5 schema without a filesystem path (in-memory/test use).
func Migrate(ctx context.Context, rw *sql.DB, enableTrigram bool) error {
	return MigratePath(ctx, "", rw, enableTrigram)
}

// MigratePath applies the idempotent v5 schema with full concurrency and upgrade
// safety (#119, #127, #128, #129):
//   - Fast read-only path: refuses user_version > currentSchemaVersion and returns
//     without taking any write lock when already up to date.
//   - Pre-upgrade backup: takes a VACUUM INTO backup before destructive < v4 drop.
//   - Atomic migration: serializes concurrent first opens via file lock + a single
//     BEGIN IMMEDIATE transaction on a pinned connection, re-reading user_version
//     inside the transaction and treating duplicate-column ALTERs idempotently.
//   - Presaturate marker: records sidera_meta('needs_presaturate', '1') whenever a
//     pre-v4 upgrade drops an existing knowledge_targets cache.
func MigratePath(ctx context.Context, dbPath string, rw *sql.DB, enableTrigram bool) error {
	isFileDB := strings.TrimSpace(dbPath) != "" && !strings.Contains(dbPath, ":memory:")

	checkReady := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) (ready bool, uv int, jm string, err error) {
		if err := q.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err != nil {
			return false, 0, "", fmt.Errorf("read user_version: %w", err)
		}
		if uv > currentSchemaVersion {
			return false, uv, "", fmt.Errorf("database schema user_version %d is newer than this sidera binary supports (%d); upgrade sidera before opening %q", uv, currentSchemaVersion, dbPath)
		}
		if isFileDB {
			if err := q.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm); err != nil {
				return false, uv, "", fmt.Errorf("read journal_mode: %w", err)
			}
		} else {
			jm = "wal"
		}
		if uv < currentSchemaVersion || !strings.EqualFold(strings.TrimSpace(jm), "wal") {
			return false, uv, jm, nil
		}
		if enableTrigram {
			var triCount int
			if err := q.QueryRowContext(ctx, `
				SELECT count(*) FROM sqlite_master
				WHERE type='table' AND name IN ('memories_fts_trigram', 'targets_fts_trigram', 'sources_fts_trigram')`).Scan(&triCount); err != nil {
				return false, uv, jm, err
			}
			if triCount < 3 {
				return false, uv, jm, nil
			}
		}
		return true, uv, jm, nil
	}

	// #119: Zero-write-lock fast path for already-migrated WAL databases.
	ready, _, _, err := checkReady(rw)
	if err != nil {
		return err
	}
	if ready {
		return nil
	}

	// #128: Serialize concurrent first opens / upgrades across processes.
	if isFileDB {
		unlock, lerr := fsutil.AcquireFileLock(ctx, dbPath+".migrate.lock")
		if lerr != nil {
			return fmt.Errorf("acquire migration lock: %w", lerr)
		}
		defer func() { _ = unlock() }()

		// Re-check after acquiring the file lock; a peer may have finished migrating.
		ready, _, _, err = checkReady(rw)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
	}

	// #129: Take a consistent VACUUM INTO backup before any destructive < v4
	// upgrade that drops knowledge_targets (memories & snapshots live in SQLite).
	if isFileDB {
		if berr := backupBeforeDestructiveUpgrade(ctx, dbPath, rw); berr != nil {
			return fmt.Errorf("pre-upgrade backup: %w", berr)
		}
	}

	// Ensure WAL mode outside the migration transaction (SQLite forbids changing
	// journal_mode inside an explicit transaction).
	if isFileDB {
		var curJM string
		_ = rw.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&curJM)
		if !strings.EqualFold(strings.TrimSpace(curJM), "wal") {
			if _, err := rw.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
				return fmt.Errorf("enable WAL journal_mode: %w", err)
			}
		}
	}

	// Run the entire migration atomically inside ONE BEGIN IMMEDIATE transaction
	// on a pinned connection (PRAGMA foreign_keys must be toggled outside the tx).
	conn, err := rw.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration conn: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable foreign_keys for migration: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `PRAGMA foreign_keys = ON`)
	}()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin immediate migration tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	// Re-read user_version inside BEGIN IMMEDIATE to defeat any lockless peer race.
	ready, uv, _, err := checkReady(conn)
	if err != nil {
		return err
	}
	if ready {
		return nil
	}

	if err := upgradeV1InTx(ctx, conn); err != nil {
		return fmt.Errorf("upgrade v1 schema: %w", err)
	}
	if err := upgradeEvidenceUniqueV3InTx(ctx, conn); err != nil {
		return fmt.Errorf("upgrade v3 proposal_evidence schema: %w", err)
	}
	droppedTargets, err := upgradeToV4InTx(ctx, conn, uv)
	if err != nil {
		return fmt.Errorf("upgrade v4 schema: %w", err)
	}
	if _, err := conn.ExecContext(ctx, coreSchemaSQL); err != nil {
		return fmt.Errorf("apply core schema: %w", err)
	}
	if err := ensureIncrementalColumnsInTx(ctx, conn); err != nil {
		return fmt.Errorf("ensure schema columns: %w", err)
	}
	if enableTrigram {
		var existed int
		_ = conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='memories_fts_trigram'`).Scan(&existed)
		var targetsTriExisted int
		_ = conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='targets_fts_trigram'`).Scan(&targetsTriExisted)
		if _, err := conn.ExecContext(ctx, trigramSchemaSQL); err != nil {
			return fmt.Errorf("apply trigram fts5 schema: %w", err)
		}
		if existed == 0 {
			for _, tbl := range []string{"memories_fts_trigram", "targets_fts_trigram", "sources_fts_trigram"} {
				if _, err := conn.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(%s) VALUES('rebuild')`, tbl, tbl)); err != nil {
					return fmt.Errorf("rebuild %s: %w", tbl, err)
				}
			}
		} else if targetsTriExisted == 0 {
			if _, err := conn.ExecContext(ctx, `INSERT INTO targets_fts_trigram(targets_fts_trigram) VALUES('rebuild')`); err != nil {
				return fmt.Errorf("rebuild targets_fts_trigram: %w", err)
			}
		}
	}
	if droppedTargets {
		if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO sidera_meta (key, value) VALUES ('needs_presaturate', '1')`); err != nil {
			return fmt.Errorf("set needs_presaturate marker: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit migration tx: %w", err)
	}
	committed = true
	return nil
}

func backupBeforeDestructiveUpgrade(ctx context.Context, dbPath string, rw *sql.DB) error {
	fi, err := os.Stat(dbPath)
	if err != nil || fi.Size() == 0 {
		return nil
	}
	var uv int
	if err := rw.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err != nil {
		return err
	}
	if uv >= 4 {
		return nil
	}
	var targetsSQL string
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_targets'`).Scan(&targetsSQL)
	if targetsSQL == "" || strings.Contains(targetsSQL, "body_excerpt") {
		return nil
	}

	bakPath := dbPath + ".pre-v4.bak"
	if _, serr := os.Stat(bakPath); serr == nil {
		bakPath = fmt.Sprintf("%s.pre-v4.%s.bak", dbPath, time.Now().UTC().Format("20060102T150405Z"))
	}
	escaped := strings.ReplaceAll(bakPath, "'", "''")
	if _, err := rw.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped)); err != nil {
		return fmt.Errorf("VACUUM INTO %q: %w", bakPath, err)
	}
	return nil
}

// upgradeToV4InTx upgrades any pre-v4 database cleanly inside the caller's
// BEGIN IMMEDIATE transaction, returning true if an existing knowledge_targets
// table (with targets or roots) was dropped and requires presaturate (#127).
func upgradeToV4InTx(ctx context.Context, conn *sql.Conn, uv int) (bool, error) {
	if uv >= 4 {
		return false, nil
	}

	var rootsSQL, targetsSQL string
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_roots'`).Scan(&rootsSQL)
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_targets'`).Scan(&targetsSQL)
	if rootsSQL == "" && targetsSQL == "" {
		return false, nil
	}

	if rootsSQL != "" && (!strings.Contains(rootsSQL, "'guardian'") || !strings.Contains(rootsSQL, "role_rules_json")) {
		hasExclude := strings.Contains(rootsSQL, "exclude_paths_json")
		hasPolicyFile := strings.Contains(rootsSQL, "policy_file")
		selectExcl := "'[]'"
		if hasExclude {
			selectExcl = "exclude_paths_json"
		}
		selectPolicyFile := "''"
		if hasPolicyFile {
			selectPolicyFile = "policy_file"
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`
			CREATE TABLE knowledge_roots_v4 (
				root_id            TEXT PRIMARY KEY,
				abs_path           TEXT NOT NULL UNIQUE,
				access_mode        TEXT NOT NULL CHECK (access_mode IN ('scan_only', 'write_target', 'read_write')),
				default_role       TEXT NOT NULL DEFAULT 'reference' CHECK (default_role IN ('skill', 'rule', 'knowledge', 'memory', 'domain', 'reference', 'custom')),
				promotion_policy   TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'quorum', 'guardian')),
				policy_file        TEXT NOT NULL DEFAULT '',
				exclude_paths_json TEXT NOT NULL DEFAULT '[]',
				role_rules_json    TEXT NOT NULL DEFAULT '[]',
				origin             TEXT NOT NULL CHECK (origin IN ('config', 'presaturate', 'runtime')),
				status             TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
				created_at         TEXT NOT NULL,
				updated_at         TEXT NOT NULL
			);
			INSERT INTO knowledge_roots_v4 (
				root_id, abs_path, access_mode, default_role, promotion_policy,
				policy_file, exclude_paths_json, role_rules_json, origin, status, created_at, updated_at
			)
			SELECT
				root_id, abs_path, access_mode, default_role, promotion_policy,
				%s, %s, '[]', origin, status, created_at, updated_at
			FROM knowledge_roots;
			DROP TABLE knowledge_roots;
			ALTER TABLE knowledge_roots_v4 RENAME TO knowledge_roots;
		`, selectPolicyFile, selectExcl)); err != nil {
			return false, fmt.Errorf("rebuild knowledge_roots to v4: %w", err)
		}
	}

	droppedTargets := false
	if targetsSQL != "" && !strings.Contains(targetsSQL, "body_excerpt") {
		var prevTargets, prevRoots int
		_ = conn.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_targets`).Scan(&prevTargets)
		if rootsSQL != "" {
			_ = conn.QueryRowContext(ctx, `SELECT count(*) FROM knowledge_roots`).Scan(&prevRoots)
		}
		dropStmts := []string{
			`DROP TRIGGER IF EXISTS targets_ai`,
			`DROP TRIGGER IF EXISTS targets_ad`,
			`DROP TRIGGER IF EXISTS targets_au`,
			`DROP TRIGGER IF EXISTS targets_trigram_ai`,
			`DROP TRIGGER IF EXISTS targets_trigram_ad`,
			`DROP TRIGGER IF EXISTS targets_trigram_au`,
			`DROP TABLE IF EXISTS targets_fts`,
			`DROP TABLE IF EXISTS targets_fts_trigram`,
			`DROP TABLE IF EXISTS knowledge_links`,
			`DROP TABLE IF EXISTS knowledge_targets`,
		}
		for _, stmt := range dropStmts {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return false, fmt.Errorf("drop derived table (%s): %w", stmt, err)
			}
		}
		if prevTargets > 0 || prevRoots > 0 {
			droppedTargets = true
		}
	}

	return droppedTargets, nil
}

// upgradeV1InTx detects a v0.1 SQLite schema (lacking 'quorum' CHECK
// constraints or v0.2 proposals columns) and rebuilds those tables losslessly.
func upgradeV1InTx(ctx context.Context, conn *sql.Conn) error {
	var rootsSQL, targetsSQL, propsSQL string
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_roots'`).Scan(&rootsSQL)
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_targets'`).Scan(&targetsSQL)
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='proposals'`).Scan(&propsSQL)

	needRoots := rootsSQL != "" && !strings.Contains(rootsSQL, "'quorum'")
	needTargets := targetsSQL != "" && !strings.Contains(targetsSQL, "'quorum'")
	needProps := propsSQL != "" && !strings.Contains(propsSQL, "patch_rev")

	if !needRoots && !needTargets && !needProps {
		return nil
	}

	if needRoots {
		if _, err := conn.ExecContext(ctx, `
			CREATE TABLE knowledge_roots_v2 (
				root_id          TEXT PRIMARY KEY,
				abs_path         TEXT NOT NULL UNIQUE,
				access_mode      TEXT NOT NULL CHECK (access_mode IN ('scan_only', 'write_target', 'read_write')),
				default_role     TEXT NOT NULL DEFAULT 'reference' CHECK (default_role IN ('skill', 'rule', 'knowledge', 'memory', 'domain', 'reference', 'custom')),
				promotion_policy TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'quorum')),
				policy_file      TEXT NOT NULL DEFAULT '',
				origin           TEXT NOT NULL CHECK (origin IN ('config', 'presaturate', 'runtime')),
				status           TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
				created_at       TEXT NOT NULL,
				updated_at       TEXT NOT NULL
			);
			INSERT INTO knowledge_roots_v2 (root_id, abs_path, access_mode, default_role, promotion_policy, policy_file, origin, status, created_at, updated_at)
			SELECT root_id, abs_path, access_mode, default_role, promotion_policy, '', origin, status, created_at, updated_at FROM knowledge_roots;
			DROP TABLE knowledge_roots;
			ALTER TABLE knowledge_roots_v2 RENAME TO knowledge_roots;
		`); err != nil {
			return fmt.Errorf("rebuild knowledge_roots: %w", err)
		}
	}

	if needTargets {
		if _, err := conn.ExecContext(ctx, `
			CREATE TABLE knowledge_targets_v2 (
				target_id        TEXT PRIMARY KEY,
				root_id          TEXT NOT NULL REFERENCES knowledge_roots(root_id) ON DELETE CASCADE,
				rel_path         TEXT NOT NULL,
				role             TEXT NOT NULL CHECK (role IN ('skill', 'rule', 'knowledge', 'memory', 'domain', 'reference', 'custom')),
				scope            TEXT NOT NULL,
				title            TEXT NOT NULL,
				summary          TEXT NOT NULL,
				tags_json        TEXT NOT NULL DEFAULT '[]',
				content_hash     TEXT NOT NULL,
				promotion_policy TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'quorum')),
				status           TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'missing', 'ignored')),
				last_indexed_at  TEXT NOT NULL,
				updated_at       TEXT NOT NULL,
				UNIQUE (root_id, rel_path)
			);
			INSERT INTO knowledge_targets_v2 SELECT * FROM knowledge_targets;
			DROP TABLE knowledge_targets;
			ALTER TABLE knowledge_targets_v2 RENAME TO knowledge_targets;
		`); err != nil {
			return fmt.Errorf("rebuild knowledge_targets: %w", err)
		}
	}

	if needProps {
		if _, err := conn.ExecContext(ctx, `
			CREATE TABLE proposals_v2 (
				proposal_id       TEXT PRIMARY KEY,
				kind              TEXT NOT NULL CHECK (kind IN ('promote_to_target', 'merge_memories', 'retire_source', 'flag_suspect', 'file_patch', 'custom')),
				change_kind       TEXT NOT NULL DEFAULT '' CHECK (change_kind IN ('', 'add', 'modify', 'delete')),
				risk_class        TEXT NOT NULL DEFAULT '',
				scope             TEXT NOT NULL,
				target_ref        TEXT NOT NULL,
				target_path       TEXT NOT NULL DEFAULT '',
				base_sha          TEXT NOT NULL DEFAULT '',
				patch_rev         INTEGER NOT NULL DEFAULT 1 CHECK (patch_rev >= 1),
				signature         TEXT NOT NULL DEFAULT '',
				summary           TEXT NOT NULL,
				rationale         TEXT NOT NULL,
				payload_json      TEXT NOT NULL DEFAULT '{}',
				evidence_ids_json TEXT NOT NULL DEFAULT '[]',
				discussion_json   TEXT NOT NULL DEFAULT '[]',
				snapshot_id       TEXT NOT NULL DEFAULT '',
				status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'applied', 'contested', 'reverted')),
				created_at        TEXT NOT NULL,
				last_evidence_at  TEXT,
				resolved_at       TEXT,
				resolved_by       TEXT,
				resolution_note   TEXT
			);
			INSERT INTO proposals_v2 (
				proposal_id, kind, scope, target_ref, summary, rationale, payload_json, evidence_ids_json,
				status, created_at, resolved_at, resolved_by, resolution_note
			)
			SELECT
				proposal_id, kind, scope, target_ref, summary, rationale, payload_json, evidence_ids_json,
				status, created_at, resolved_at, resolved_by, resolution_note
			FROM proposals;
			DROP TABLE proposals;
			ALTER TABLE proposals_v2 RENAME TO proposals;
		`); err != nil {
			return fmt.Errorf("rebuild proposals: %w", err)
		}
	}

	return nil
}

// upgradeEvidenceUniqueV3InTx upgrades an existing proposal_evidence table
// whose UNIQUE constraint omitted patch_rev.
func upgradeEvidenceUniqueV3InTx(ctx context.Context, conn *sql.Conn) error {
	var evSQL string
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='proposal_evidence'`).Scan(&evSQL)
	if evSQL == "" || strings.Contains(evSQL, "UNIQUE (proposal_id, patch_rev, root_conv_id, task_id, kind)") {
		return nil
	}

	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE proposal_evidence_v3 (
			evidence_id    TEXT PRIMARY KEY,
			proposal_id    TEXT NOT NULL REFERENCES proposals(proposal_id) ON DELETE CASCADE,
			kind           TEXT NOT NULL CHECK (kind IN ('hit', 'verified', 'failed', 'objection')),
			patch_rev      INTEGER NOT NULL DEFAULT 1 CHECK (patch_rev >= 1),
			root_conv_id   TEXT NOT NULL,
			task_id        TEXT NOT NULL,
			task_type      TEXT NOT NULL DEFAULT '',
			identity       TEXT NOT NULL DEFAULT '',
			objection_type TEXT NOT NULL DEFAULT '' CHECK (objection_type IN ('', 'wrong', 'narrower', 'conflicts', 'outdated')),
			note           TEXT NOT NULL DEFAULT '',
			source_file    TEXT NOT NULL DEFAULT '',
			created_at     TEXT NOT NULL,
			UNIQUE (proposal_id, patch_rev, root_conv_id, task_id, kind)
		);
		INSERT INTO proposal_evidence_v3 (
			evidence_id, proposal_id, kind, patch_rev, root_conv_id, task_id,
			task_type, identity, objection_type, note, source_file, created_at
		)
		SELECT
			evidence_id, proposal_id, kind, patch_rev, root_conv_id, task_id,
			task_type, identity, objection_type, note, source_file, created_at
		FROM proposal_evidence;
		DROP TABLE proposal_evidence;
		ALTER TABLE proposal_evidence_v3 RENAME TO proposal_evidence;
		CREATE INDEX IF NOT EXISTS idx_evidence_proposal ON proposal_evidence (proposal_id, kind, patch_rev);
	`); err != nil {
		return fmt.Errorf("rebuild proposal_evidence: %w", err)
	}
	return nil
}

func addColumnIdempotent(ctx context.Context, conn *sql.Conn, table, col, def string) error {
	var tblSQL string
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&tblSQL)
	if tblSQL == "" || strings.Contains(tblSQL, col) {
		return nil
	}
	_, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, col, def))
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
		return nil
	}
	return err
}

func ensureIncrementalColumnsInTx(ctx context.Context, conn *sql.Conn) error {
	cols := []struct {
		table string
		col   string
		def   string
	}{
		{"proposals", "patch_sha", "TEXT NOT NULL DEFAULT ''"},
		{"proposals", "created_by", "TEXT NOT NULL DEFAULT ''"},
		{"proposals", "revised_by", "TEXT NOT NULL DEFAULT ''"},
		{"proposals", "authors_json", "TEXT NOT NULL DEFAULT '[]'"},
		{"proposals", "approved_patch_rev", "INTEGER NOT NULL DEFAULT 0"},
		{"proposals", "approved_patch_sha", "TEXT NOT NULL DEFAULT ''"},
		{"proposals", "approved_by", "TEXT NOT NULL DEFAULT ''"},
		{"proposals", "applied_by", "TEXT NOT NULL DEFAULT ''"},
		{"proposal_evidence", "patch_sha", "TEXT NOT NULL DEFAULT ''"},
		{"diagnose_dismissals", "seen_value", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		if err := addColumnIdempotent(ctx, conn, c.table, c.col, c.def); err != nil {
			return fmt.Errorf("add %s.%s: %w", c.table, c.col, err)
		}
	}
	return nil
}
