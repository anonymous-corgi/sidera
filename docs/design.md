# Sidera v0.6.0 Design

Sidera is a **simple local file index with plain-copy safety backups**. Files under configured roots are the sole source of truth; the local SQLite database is a strictly rebuildable search cache.

## Architecture

```text
<home>/sidera.yaml ──> scanner ──> index.db (local disk, rebuildable cache) ──> recall / catalog
                          │
                          └──> <home>/.sidera/backup/ (plain copies) ──> history / restore
roots under <home> = source of truth
```

- **Local-disk SQLite cache**: `index.db` uses WAL mode, `busy_timeout`, and `PRAGMA user_version = 600`. On Linux, `statfs` refuses network/FUSE mounts so WAL locking stays safe. On schema version mismatch or DB corruption, Sidera drops and rebuilds the cache automatically; `sidera discover --rebuild` forces a full rebuild.
- **Local concurrency**: Writes to SQLite serialize through `flock(<db>.lock)` and a single RW pool; reads run concurrently on a separate `query_only=ON` RO pool.
- **Safety invariants**: All file writes use temp + `fsync` + `rename`. Target paths are symlink-confined under their root. Subtrees that return scan errors are exempt from deletion during `discover`.

## Indexing & Ranking Pipeline

1. **Crawl (`internal/index/crawl.go`)**: Walks each configured root up to depth 5 (skipping dotfiles, build/VCS dirs, excluded globs, and files > 256 KiB). Extracts YAML frontmatter (`title`/`name`, `description`/`summary`, `role`, `scope`, `tags`, `aliases`, `knowledge_kind`, `volatility`, `canonical_status`/`status`, `superseded_by`, `authority_weight`, `verified_at`), Markdown headings, preview snippets, and body excerpts (up to 16,384 runes).
2. **Graph & Families**: Resolves `parent_skill_key` for files nested under `SKILL.md`, extracts internal Markdown/wiki links and unique filename mentions into `knowledge_links` (`inlink_count`), and groups versioned filenames (`-v1`, `-v2`, `-master`, `-draft`) into deterministic version families.
3. **Dual FTS5 + Ranking (`internal/index/fts.go`, `internal/index/recall.go`)**:
   - Primary `targets_fts` (`unicode61 remove_diacritics 2`) + `targets_fts_trigram` (`trigram`) + short-term CJK `LIKE` + exact filename / `root:path` lookup.
   - Weighted BM25 across title, aliases, tags, headings, summary, body excerpt, path, and role.
   - Per-token IDF-weighted coverage + title coverage, role priors, scope boosts, authority weights, canonical/superseded multipliers, inlink boosts, stateful freshness decay, skill sub-asset lifting, and deterministic tie-breaking.
   - `--explain` exposes every multiplier in `score_breakdown`.

## Plain-Copy Backup Design

```text
<home>/.sidera/backup/<root_id>/<rel_path>/
  20261217T100501.000000Z_ab12cd34.md
```

- On `discover`, each non-binary, non-excluded file within `backup.max_file_bytes` (default 1 MiB) is compared against its newest backup copy. When content changes, current bytes and permission bits are written atomically via temp + rename, then oldest copies beyond `backup.keep` (default 10) are pruned.
- No distributed locks or event logs are used: concurrent sessions capturing the same bytes are idempotent.
- `sidera mcp` runs a background `discover` every `backup.auto_scan` (default `5m`; `0` disables) so edits are captured even if an agent does not manually invoke `discover`.
- `sidera history <root>:<path>` lists versions (`--show <ts|sha8>` prints raw bytes).
- `sidera restore <root>:<path> [<ts|sha8>]` captures the current file first (making restore undoable), then atomically restores bytes and file mode (defaulting to the previous distinct version).
