package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const coreSchemaSQL = `
CREATE TABLE IF NOT EXISTS knowledge_roots (
    root_id            TEXT PRIMARY KEY,
    abs_path           TEXT NOT NULL UNIQUE,
    access_mode        TEXT NOT NULL CHECK (access_mode IN ('scan_only', 'write_target', 'read_write')),
    default_role       TEXT NOT NULL DEFAULT 'reference' CHECK (default_role IN ('skill', 'rule', 'knowledge', 'memory', 'domain', 'reference', 'custom')),
    promotion_policy   TEXT NOT NULL DEFAULT 'human_review' CHECK (promotion_policy IN ('human_review', 'pr_only', 'auto', 'read_only', 'quorum')),
    policy_file        TEXT NOT NULL DEFAULT '',
    exclude_paths_json TEXT NOT NULL DEFAULT '[]',
    origin             TEXT NOT NULL CHECK (origin IN ('config', 'presaturate', 'runtime')),
    status             TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS knowledge_targets (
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

CREATE INDEX IF NOT EXISTS idx_targets_scope_role ON knowledge_targets (scope, role, status);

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
    summary,
    tags_json,
    rel_path,
    role,
    content='knowledge_targets',
    content_rowid='rowid',
    tokenize='unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS targets_ai AFTER INSERT ON knowledge_targets BEGIN
    INSERT INTO targets_fts(rowid, title, summary, tags_json, rel_path, role)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.rel_path, new.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_ad AFTER DELETE ON knowledge_targets BEGIN
    INSERT INTO targets_fts(targets_fts, rowid, title, summary, tags_json, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.rel_path, old.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_au AFTER UPDATE OF title, summary, tags_json, rel_path, role ON knowledge_targets BEGIN
    INSERT INTO targets_fts(targets_fts, rowid, title, summary, tags_json, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.rel_path, old.role);
    INSERT INTO targets_fts(rowid, title, summary, tags_json, rel_path, role)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.rel_path, new.role);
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
    summary,
    tags_json,
    rel_path,
    role,
    content='knowledge_targets',
    content_rowid='rowid',
    tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS targets_trigram_ai AFTER INSERT ON knowledge_targets BEGIN
    INSERT INTO targets_fts_trigram(rowid, title, summary, tags_json, rel_path, role)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.rel_path, new.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_trigram_ad AFTER DELETE ON knowledge_targets BEGIN
    INSERT INTO targets_fts_trigram(targets_fts_trigram, rowid, title, summary, tags_json, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.rel_path, old.role);
END;

CREATE TRIGGER IF NOT EXISTS targets_trigram_au AFTER UPDATE OF title, summary, tags_json, rel_path, role ON knowledge_targets BEGIN
    INSERT INTO targets_fts_trigram(targets_fts_trigram, rowid, title, summary, tags_json, rel_path, role)
    VALUES ('delete', old.rowid, old.title, old.summary, old.tags_json, old.rel_path, old.role);
    INSERT INTO targets_fts_trigram(rowid, title, summary, tags_json, rel_path, role)
    VALUES (new.rowid, new.title, new.summary, new.tags_json, new.rel_path, new.role);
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

// Migrate applies the idempotent schema, transparently upgrades v1/v2 tables
// when opening an existing database, and creates optional trigram FTS5 tables.
func Migrate(ctx context.Context, rw *sql.DB, enableTrigram bool) error {
	if err := upgradeV1IfNeeded(ctx, rw); err != nil {
		return fmt.Errorf("upgrade v1 schema: %w", err)
	}
	if err := upgradeEvidenceUniqueV3IfNeeded(ctx, rw); err != nil {
		return fmt.Errorf("upgrade v3 proposal_evidence schema: %w", err)
	}
	if _, err := rw.ExecContext(ctx, coreSchemaSQL); err != nil {
		return fmt.Errorf("apply core schema: %w", err)
	}
	if err := ensureRootExcludePathsColumn(ctx, rw); err != nil {
		return fmt.Errorf("ensure knowledge_roots.exclude_paths_json: %w", err)
	}
	if err := ensurePatchSHAColumns(ctx, rw); err != nil {
		return fmt.Errorf("ensure patch_sha columns: %w", err)
	}
	if enableTrigram {
		var existed int
		_ = rw.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='memories_fts_trigram'`).Scan(&existed)
		if _, err := rw.ExecContext(ctx, trigramSchemaSQL); err != nil {
			return fmt.Errorf("apply trigram fts5 schema: %w", err)
		}
		if existed == 0 {
			for _, tbl := range []string{"memories_fts_trigram", "targets_fts_trigram", "sources_fts_trigram"} {
				if _, err := rw.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(%s) VALUES('rebuild')`, tbl, tbl)); err != nil {
					return fmt.Errorf("rebuild %s: %w", tbl, err)
				}
			}
		}
	}
	return nil
}

// upgradeV1IfNeeded detects a v0.1 SQLite schema (lacking 'quorum' CHECK
// constraints or v0.2 proposals columns) and rebuilds those tables losslessly.
func upgradeV1IfNeeded(ctx context.Context, rw *sql.DB) error {
	var rootsSQL, targetsSQL, propsSQL string
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_roots'`).Scan(&rootsSQL)
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_targets'`).Scan(&targetsSQL)
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='proposals'`).Scan(&propsSQL)

	needRoots := rootsSQL != "" && !strings.Contains(rootsSQL, "'quorum'")
	needTargets := targetsSQL != "" && !strings.Contains(targetsSQL, "'quorum'")
	needProps := propsSQL != "" && !strings.Contains(propsSQL, "patch_rev")

	if !needRoots && !needTargets && !needProps {
		return nil
	}

	if _, err := rw.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() {
		_, _ = rw.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
	}()

	tx, err := rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if needRoots {
		if _, err := tx.ExecContext(ctx, `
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
		if _, err := tx.ExecContext(ctx, `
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
		if _, err := tx.ExecContext(ctx, `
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

	return tx.Commit()
}

// upgradeEvidenceUniqueV3IfNeeded upgrades an existing proposal_evidence table
// whose UNIQUE constraint omitted patch_rev so independent sessions can
// re-verify after SUPERSEDE bumps patch_rev.
func upgradeEvidenceUniqueV3IfNeeded(ctx context.Context, rw *sql.DB) error {
	var evSQL string
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='proposal_evidence'`).Scan(&evSQL)
	if evSQL == "" || strings.Contains(evSQL, "UNIQUE (proposal_id, patch_rev, root_conv_id, task_id, kind)") {
		return nil
	}

	if _, err := rw.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() {
		_, _ = rw.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
	}()

	tx, err := rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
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
	return tx.Commit()
}

func ensureRootExcludePathsColumn(ctx context.Context, rw *sql.DB) error {
	var rootsSQL string
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='knowledge_roots'`).Scan(&rootsSQL)
	if rootsSQL == "" || strings.Contains(rootsSQL, "exclude_paths_json") {
		return nil
	}
	_, err := rw.ExecContext(ctx, `ALTER TABLE knowledge_roots ADD COLUMN exclude_paths_json TEXT NOT NULL DEFAULT '[]'`)
	return err
}

func ensurePatchSHAColumns(ctx context.Context, rw *sql.DB) error {
	var propsSQL string
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='proposals'`).Scan(&propsSQL)
	if propsSQL != "" && !strings.Contains(propsSQL, "patch_sha") {
		if _, err := rw.ExecContext(ctx, `ALTER TABLE proposals ADD COLUMN patch_sha TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	var evSQL string
	_ = rw.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='proposal_evidence'`).Scan(&evSQL)
	if evSQL != "" && !strings.Contains(evSQL, "patch_sha") {
		if _, err := rw.ExecContext(ctx, `ALTER TABLE proposal_evidence ADD COLUMN patch_sha TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}
