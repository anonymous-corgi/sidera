# Sidera v0.6.0 Design

Sidera is a **simple local file index with plain-copy safety backups**. Files under configured roots are the sole source of truth; the local SQLite database is a strictly rebuildable search cache.

## Architecture

```text
<home>/sidera.yaml ──> scanner ──> ~/.local/share/sidera/<slug>-<sha8>.db (local cache) ──> recall / catalog
                          │
                          └──> <home>/.sidera/backup/ (plain copies) ──> history / restore
roots under <home> = source of truth
```

- **Local-disk SQLite cache**: Defaults to `~/.local/share/sidera/<home-basename>-<sha8>.db` (derived from the canonical `home` path so multiple homes never collide). Uses enforced WAL mode (`PRAGMA journal_mode = WAL` verified), `busy_timeout`, `PRAGMA application_id = 0x53445241` (`"SDRA"`), `PRAGMA user_version = 601`, and `sidera_meta['home']`. On Linux, `statfs` refuses network/FUSE mounts and fails closed if `statfs` errors.
- **Safe cache ownership & rebuild**: Ordinary `Open` never deletes foreign files, unrelated SQLite databases, legacy v0.5 databases, caches owned by another home, or corrupt/unreadable caches — it refuses with an actionable error. Only a positively identified Sidera v0.6+ cache matching the current home auto-rebuilds on a `user_version` mismatch. `sidera discover --rebuild` explicitly recreates a corrupted Sidera cache (still refusing foreign files or another home's cache).
- **Local concurrency**: Writes serialize through `flock(<db>.lock)` and a single RW pool; reads run concurrently on a separate `query_only=ON` RO pool. Both `recall` and `catalog` auto-bootstrap an empty DB on first call.
- **Safety invariants**: All file writes use temp + `fsync` + `rename` (with warnings rather than silent failure if `chmod` is refused on a mounted filesystem). Target paths are symlink-confined under their root. All crawl, link-recompute, catalog snippet, and backup reads check regular-file type (`lstat` + `O_NONBLOCK` + `fstat`) and bound read sizes so FIFOs/devices cannot hang scans. Subtrees that return scan errors are exempt from deletion during `discover`.
- **"0 files seen" guard**: If a previously populated root yields 0 indexable files with no walk errors (for example, an unmounted share), `discover` warns and preserves existing entries rather than wiping the index. Run `sidera discover --rebuild` to force removal of all entries.

## Indexing & Ranking Pipeline

1. **Crawl (`internal/index/crawl.go`)**:
   - Indexes text/config files up to depth 5 (skipping dotfiles, build/VCS dirs, excluded globs, and files > 256 KiB).
   - Evaluates per-root `role_rules` (first-match-wins glob setting `role`, `knowledge_kind`, and `volatility`) before YAML frontmatter overrides (`title`/`name`, `description`/`summary`, `role`, `scope`, `tags`, `aliases`, `knowledge_kind`, `volatility`, `canonical_status`/`status`, `superseded_by`, `authority_weight`, `verified_at`).
   - Extracts Markdown headings, preview snippets, and body excerpts (up to 16,384 runes). Catalog `l0`/`index` snippet fallback reads are likewise bounded to 256 KiB.
   - **Unchanged-file fast-path (`updated_at` semantics)**: Each indexed target stores `file_mtime_ns` and `file_size`. On subsequent `discover` runs, when a file's mtime and size are unchanged (and a backup copy exists if backups are enabled), Sidera skips file reads, SQLite upserts, FTS re-indexing, and link recomputation. Consequently, `updated_at` records when a target was last indexed/updated rather than the most recent scan time (`content_changed_at` continues to track content/mtime changes). Changing a root's `default_role`, `exclude`, or `role_rules` invalidates the fast-path for that root automatically.
2. **Graph & Families**:
   - Resolves `parent_skill_key` for files nested under `SKILL.md`.
   - Extracts internal Markdown links, `[[wiki]]` links, and unique filename mentions into `knowledge_links` (`inlink_count`), reusing bytes already read during the crawl.
   - Groups versioned filenames (`-v1`, `-v2`, `-master`, `-draft`) into deterministic version families.
3. **Dual FTS5 + Ranking (`internal/index/fts.go`, `internal/index/recall.go`)**:
   - Primary `targets_fts` (`unicode61 remove_diacritics 2`) + `targets_fts_trigram` (`trigram`) + short-term CJK/EN `LIKE` + exact filename / `root:path` lookup.
   - Weighted BM25 across title, aliases, tags, headings, summary, body excerpt, path, and role.
   - Per-token IDF-weighted coverage + title coverage, role priors, scope boosts, authority weights, canonical/superseded multipliers, inlink boosts, stateful freshness decay, skill sub-asset lifting, and deterministic tie-breaking.
   - `canonical_status` semantics: default is `active` (1.0x prior); `canonical` applies a 1.25x prior boost; `draft` applies 0.70x (unless explicitly targeted); `superseded_heuristic` applies 0.50x demotion; `superseded` applies 0.25x demotion and is hidden by default when a live successor is in the result set; `archived` is excluded by default. Because `active` is indistinguishable from the default, frontmatter `canonical_status: active` does not pin an older version-family file against heuristic demotion; set `canonical_status: canonical` to pin it explicitly.
   - `--explain` exposes every constituent multiplier (`base`, `cov`, `rel`, `scope`, `role`, `canon`, `auth`, `inlink`, `fresh`, `prior`, `dem`, `final`) in both JSON and text output.

## Plain-Copy Backup Design

```text
<home>/.sidera/backup/<root_id>/<rel_path>/
  20261217T100501.000000Z_ab12cd34.md
```

- **Coverage (decoupled from index depth)**: During `discover`, Sidera backs up every regular file under each configured root at any directory depth — skipping only excluded paths, dot directories, build/VCS/vendor skip directories, files larger than `backup.max_file_bytes` (default 1 MiB), and binary files (NUL byte or >30% control bytes in the first 8 KiB).
- **Dedup & duplicate collapse**: Before writing a new copy, Sidera compares full bytes (not just sha8+size) against the newest copy. During pruning, adjacent byte-identical copies (such as two concurrent sessions writing identical content on different machines) are collapsed, keeping the earliest copy, before trimming oldest copies beyond `backup.keep` (default 10). Prune errors other than `ENOENT` are surfaced.
- **Failure visibility**: `discover` counts backup failures in `backup_failures` (setting `status: "partial"` when > 0); `sidera mcp` auto-scan logs rate-limited warnings to `stderr`; `sidera doctor` test-writes the backup directory.
- **Background auto-scan**: `sidera mcp` runs `discover` every `backup.auto_scan` (default `5m`; `0` disables; minimum `10s`).
- **History & restore safety**:
  - `sidera history <root>:<path>` lists versions (`--show <ts|sha8>` prints raw bytes).
  - `sidera restore <root>:<path> [<ts|sha8>]` resolves the selector and reads the target backup bytes *before* capturing or pruning (so the selected copy can never be pruned even at the `keep` boundary). If the destination exists, it must be a regular file and its current bytes are captured unconditionally (ignoring `max_file_bytes`, binary, and `keep: 0` skip rules so restore is always undoable); if reading or capturing the current file fails, `restore` returns a non-zero error and leaves the destination untouched.
- **Trust & permission model**: Backups are stored inside `<home>/.sidera/backup/` (`0755` directories, original file permission bits on copies) for trusted single-user or team-shared workspaces (such as shared network dirs); Sidera does not attempt multi-tenant isolation or kernel-level symlink TOCTOU locking.
