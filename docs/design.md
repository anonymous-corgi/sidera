# Sidera v0.6.2 Design

Sidera is a **simple local file index with content-addressed plain-copy safety backups**. Files under configured roots are the sole source of truth; the local SQLite database is a strictly rebuildable search cache.

## Architecture

```text
<home>/sidera.yaml ──> scanner ──> ~/.local/share/sidera/<slug>-<sha8>.db (local cache) ──> recall / catalog
                          │
                          └──> <home>/.sidera/backup/ (content-addressed plain copies) ──> history / restore
roots under <home> = source of truth
```

- **Local-disk SQLite cache**: Defaults to `~/.local/share/sidera/<home-basename>-<sha8>.db` (derived from the canonical `home` path so multiple homes never collide). Uses enforced WAL mode (`PRAGMA journal_mode = WAL` verified), `busy_timeout`, `PRAGMA application_id = 0x53445241` (`"SDRA"`), `PRAGMA user_version = 604`, and `sidera_meta['home']` / `sidera_meta['config_home']`. `knowledge_roots` stores both the resolved `abs_path` and configured `config_path`. On Linux, `statfs` refuses network/FUSE mounts and fails closed if `statfs` errors.
- **Zero-unlink DB safety, schema refusal & `quick_check` placement**:
  - Sidera **never unlinks** a database file.
  - A missing or 0-byte file at `database:` is initialized cleanly in place.
  - For any non-empty existing file, Sidera requires **all three** ownership proofs to succeed: `PRAGMA application_id == 0x53445241`, readable `PRAGMA user_version`, and readable `sidera_meta['home'] == canonical_home` (with `config_home` fallback only when resolving a symlinked home hits a transient FS error). If any read fails (including transient errors, corruption, foreign files, unrelated SQLite DBs, legacy v0.5 DBs, or another home's cache), Sidera refuses with an actionable error (`move it aside or set database:`).
  - A newer on-disk `user_version` than the binary is **refused** with an upgrade message — never dropped or downgraded. Only older owned schemas (`uv < schemaVersion`) or explicit `sidera discover --rebuild` drop and recreate tables **inside a single transaction on the open handle** (no unlink, no WAL split).
  - Normal opens (`Open`, `OpenReadOnly`) skip `PRAGMA quick_check` (checking only ownership, schema version, WAL, and required tables) to avoid full-DB scans on every CLI invocation. `PRAGMA quick_check` runs in `sidera doctor` and `sidera discover --rebuild` (`OpenForRebuild` and post-rebuild verification).
- **Absolute-paths-only interface**:
  - Every `recall` and `catalog` output (all views `l0`, `index`, `roots`, `targets`; text, `--json`, and MCP) identifies files and roots solely by `path` (the absolute filesystem path), omitting `target_key` and `rel_path` while preserving `root_id` as an attribute (`parent_skill_path`, `superseded_by`, and `matched_subassets` also resolve to absolute paths).
  - `history` and `restore` (CLI and MCP `path` parameter) accept an absolute path and map it to `(root, rel)` internally via longest-prefix matching against configured roots after resolving parent symlinks (never dereferencing the leaf, so `restore` refuses leaf symlinks without modifying their referent while `history` still lists past versions). Legacy `root:rel` arguments are rejected with an actionable hint to pass the absolute path; paths outside every configured root are rejected.
- **Symlinked home/root & transient FS error resilience**:
  - Component-by-component symlink resolution resolves missing trailing directories (such as a not-yet-created `.sidera/backup` under a symlinked home) consistently in `ConfinedPath`, while surfacing non-`ENOENT` errors (`EACCES`, `EIO`, `ENOTCONN`, `ETIMEDOUT`) instead of silently falling back to unresolved paths.
  - Transient `stat`, `readdir` (including root-level `ReadDir`), or `EvalSymlinks` failures never delete a root's targets/`backup_state` or rewrite its `abs_path`.
  - Read-only CLI commands (`recall`, `catalog`, `history`, `doctor`, and `restore`'s DB open) use `OpenReadOnly` (`mode=ro&query_only=ON`) and **never mutate `knowledge_roots` records**.
- **Concurrency, commit guard & non-blocking reads**:
  - Two distinct local locks separate slow network I/O from fast local SQLite writes: `<db>.scan.lock` serializes concurrent `discover` runs on the same DB, while `<db>.lock` guards only short local SQLite schema/apply transactions (typically milliseconds).
  - Readers (`recall`, `catalog`, `history`, `doctor`, and `restore`) **never acquire `<db>.scan.lock`**; steady-state opens verify ownership, schema, WAL, and required tables on the `query_only=ON` RO pool with **zero flock**, serving WAL snapshot reads while a long `discover` is running.
  - `discover` snapshots `user_version`, `scan_generation`, active roots (`abs_path` + `config_hash`), and cached file metadata in one consistent RO transaction at scan start, executes all filesystem work outside any DB lock using a bounded worker pool (`scan_workers`, default `16`, min `1`), and re-verifies `user_version`, `scan_generation`, and all active roots' `abs_path` + `config_hash` inside the Phase 3 commit transaction. If any changed mid-scan, the commit aborts with zero writes and returns `status: "aborted"` plus a retryable warning.
  - Background `sidera mcp` auto-scan runs one non-blocking `discover` immediately at startup (without delaying MCP tool calls) and then ticks on the `backup.auto_scan` cadence. Coordination across processes sharing a DB uses `sidera_meta['last_scan_at']` (stamped at scan start; skips ticks when `< backup.auto_scan / 2` ago) and a non-blocking try-lock on `<db>.scan.lock`.
  - Both `recall` and `catalog` auto-bootstrap an unindexed root on first call, but **never** trigger a full graph recompute or file re-read when `links_computed` is absent — they serve existing links and let the next `discover` repair them.
- **Safety invariants**: File writes use atomic temp + file `fsync` + `rename`. Target paths are symlink-confined under their root. All crawl, link-recompute, catalog snippet, and backup reads verify regular-file type (`Lstat` + `O_NONBLOCK` + `Fstat`) and bound read sizes so FIFOs/devices cannot hang scans. Subtrees returning walk errors are exempt from deletion during `discover`.
- **"0 files seen" guard**: If a previously populated root yields 0 indexable files with no walk errors (e.g., an unmounted share), `discover` warns and preserves existing entries; run `sidera discover --rebuild` to force removal.

## Indexing & Ranking Pipeline

1. **Crawl (`internal/index/crawl.go`)**:
   - Indexes text/config files up to depth 5 (skipping dotfiles, build/VCS dirs, excluded globs, and files > 256 KiB).
   - Evaluates per-root `role_rules` (first-match-wins glob setting `role`, `knowledge_kind`, and `volatility`) before YAML frontmatter overrides (`title`/`name`, `description`/`summary`, `role`, `scope`, `tags`, `aliases`, `knowledge_kind`, `volatility`, `canonical_status`/`status`, `superseded_by`, `authority_weight`, `verified_at`).
   - Extracts Markdown headings, preview snippets, and body excerpts (up to 16,384 runes).
   - **Single-stat fast-path & 24h backup verify (`updated_at` semantics)**: Each indexed target caches `file_size`, `file_mtime_ns`, `file_ctime_ns`, `file_inode`, `stat_checked_ns`, and `backup_sha16` on `knowledge_targets` (and backup-only files cache the same fields in `backup_state`). Because the parallel walker skips symlinks at every directory level and checks `Lstat` once per file, an unchanged file (all four stat fields match outside a 50ms coarse-ctime racy window **and** cached `backup_sha16` matches `content_hash[:16]` or `SKIP:binary`) requires **at most 1 `lstat`, 0 file reads, and 0 backup-dir `ReadDir`s**. Full backup-dir verification (`NewestSHA16`) runs only when DB state requires it (missing/failed capture or newly enabled backups) or at most once per 24h per DB (`sidera_meta['last_full_verify_at']`). Otherwise Sidera reads and hashes the file (catching same-size preserved-mtime edits and retrying failed captures); if the hash matches an unchanged row, only the stat/backup cache refreshes without touching `updated_at` or FTS. Consequently, `updated_at` reflects when a target was last indexed/updated rather than the most recent scan time (`content_changed_at` continues to track content/mtime changes). Changing a root's `default_role`, `exclude`, or `role_rules` invalidates the fast-path for that root automatically.
2. **Graph & Families (durable invalidation; `incremental == rebuild`)**:
   - Every target mutation transaction and every root deletion/identity/config change in `syncConfigRoots` durably deletes `sidera_meta['links_computed']` and increments `sidera_meta['scan_generation']` in the same transaction. Graph recomputation runs exclusively inside `discover` under `<db>.scan.lock` after the root commit, reads its target snapshot and `scan_generation` from one consistent WAL read transaction, and writes `knowledge_links`/`links_computed` only if `scan_generation` is unchanged in the commit transaction.
   - `raw_canonical_status` and `raw_superseded_by` store frontmatter values separately from effective `canonical_status`/`superseded_by`, so `recomputeLinksAndFamilies` always recomputes `parent_skill_key`, `knowledge_links` (`inlink_count`), and version families cleanly from scratch (`incremental == rebuild`). Link recomputation reuses bytes already read during the scan and falls back to bounded `ReadRegularFile` (256 KiB) or cached `body_excerpt` if a file becomes unreadable.
3. **Dual FTS5 + Ranking (`internal/index/fts.go`, `internal/index/recall.go`)**:
   - Primary `targets_fts` (`unicode61 remove_diacritics 2`) + `targets_fts_trigram` (`trigram`) + short-term CJK/EN `LIKE` + exact filename / `root:path` lookup.
   - Weighted BM25 across title, aliases, tags, headings, summary, body excerpt, path, and role, combined with IDF-weighted coverage, role priors, scope boosts, authority weights, canonical/superseded multipliers, inlink boosts, stateful freshness decay, skill sub-asset lifting, and deterministic tie-breaking.
   - `canonical_status` semantics: default is `active` (1.0x prior); `canonical` applies a 1.25x prior boost; `draft` applies 0.70x (unless explicitly targeted); `superseded_heuristic` applies 0.50x demotion; `superseded` applies 0.25x demotion and is hidden by default when a live successor is in the result set; `archived` is excluded by default. Because `active` is indistinguishable from the default, frontmatter `canonical_status: active` does not pin an older version-family file against heuristic demotion; set `canonical_status: canonical` to pin it explicitly.
   - `--explain` exposes every constituent multiplier (`base`, `cov`, `rel`, `scope`, `role`, `canon`, `auth`, `inlink`, `fresh`, `prior`, `dem`, `final`) in both JSON and text output.
4. **Catalog (`internal/index/catalog.go`)**:
   - Views: `l0` (roots, scopes, and token-budgeted targets in both JSON and text), `index` (compact one-line-per-doc map), `roots`, and `targets` (implied when `--changed-since` is set).
   - Unfiltered target lists order deterministically by `updated_at DESC, target_key ASC` (a deliberate deterministic tie-break delta from legacy's per-row scan-time ordering; limited slices reflect this stable order). Catalog `l0`/`index` frontmatter snippet fallback reads are bounded to 256 KiB via `ReadRegularFile`.

## Plain-Copy Backup Design

```text
<home>/.sidera/backup/<root_id>/<rel_path>/
  a1b2c3d4e5f60718.md
```

- **Content-addressed, race-free storage**:
  - Copies are named `<sha256-hex-16><ext>`; version ordering is the copy file's `mtime` (ties broken by filename ascending).
  - Publishing uses atomic temp + file `fsync` + `rename` (proven working on x20 FUSE where `link(2)` returns `EPERM`). **Rationale**: because the filename is the content hash, a concurrent atomic `rename` of identical bytes over the same name is harmless. Before creating any temp file, if the target filename already exists, Sidera reads and compares full bytes: if the existing copy's own SHA-256 prefix does not match its filename (a torn or corrupted copy), Sidera treats it as absent and republishes atomically over it; only a true `sha16` collision (two distinct intact payloads hashing to the same prefix) is refused without writing.
  - **Zero-write no-op & ownership-free bump**: On capture, Sidera lists the copy directory first. If the newest copy's bytes already match the current content, it does nothing (zero temp writes, zero directory mtime changes). If a matching copy exists but is not newest (`A → B → A`), Sidera bumps its mtime via `unix.UtimesNano(path, nil)` (requires only file write permission, never file ownership), and on error or non-advancing mtime falls back to atomic temp + `fsync` + `rename` over the copy (requires only directory write permission).
  - Concurrent writers across separate machines/DBs capturing identical bytes converge on one file; concurrent writers capturing different bytes publish distinct names.
  - Prune is deterministic and shared: sort by `(mtime desc, name asc)`, keep the newest `backup.keep` copies, **never delete the copy whose bytes match the file's current content** (even if its mtime is stale), delete the rest, and ignore `ENOENT` (surfacing all other remove errors).
  - **Integrity verification & corrupt-copy recovery**: Both `history --show` and `restore` verify that a copy's SHA-256 prefix matches its `<sha16>` filename before reading/applying it. Explicit selectors (`<index>` or `<sha-prefix>`) targeting a corrupted copy refuse with a clear error; automatic `previous` selection (used identically by `history --show previous` and `restore [previous]`) skips corrupted copies with a warning and selects the newest intact copy differing from the live file. The 24h full verification (`NewestSHA16`) also validates newest-copy hashes so torn copies are automatically repaired on recapture.
- **Coverage (decoupled from index depth)**:
  - During `discover`, Sidera backs up every regular file under each configured root at any directory depth — skipping only configured `exclude` globs, dot directories (e.g. `.git`, `.sidera`), common VCS/build/vendor directories (`node_modules`, `vendor`, `dist`, `build`, `target`, `__pycache__`), files larger than `backup.max_file_bytes` (default 1 MiB), and binary files (NUL byte or >30% control bytes in the first 8 KiB).
  - `backup.keep` must be `0` (disabled) or `>= 2` (default `10`), guaranteeing undo always survives.
- **Failure visibility**: `discover` counts backup failures in `backup_failures` (setting `status: "partial"` when > 0); failed captures are automatically retried on the next scan because the fast-path verifies the newest copy's `sha16`; `sidera mcp` auto-scan logs rate-limited warnings to `stderr`; `sidera doctor` test-writes the backup directory.
- **Background auto-scan**: `sidera mcp` runs one non-blocking `discover` immediately at startup, then repeats every `backup.auto_scan` (default `5m`; `0` disables; minimum `10s`).
- **History & 4-step restore safety**:
  - `sidera history <abs-path>` lists copies newest-first with 1-based index, `sha16`, `mtime`, size, and mode (`--show <index|sha-prefix|previous>` prints raw bytes, where `previous` matches `restore previous` = newest intact copy differing from the live file, skipping corrupt copies with a warning; prefer sha prefixes over numeric indexes when background auto-scans are running since indexes shift when new copies are added).
  - `sidera restore <abs-path> [<index|sha-prefix|previous>]` (default `previous` = newest intact copy whose bytes differ from the current file):
    1. Verifies existing destination is a regular file, reads current bytes, resolves the selector, and reads + SHA-verifies the chosen copy into memory first.
    2. Captures or bumps the current file unconditionally (ignoring `max_file_bytes`, binary, and `keep: 0` skip rules); refuses with a non-zero exit and leaves the destination untouched on any read/capture error.
    3. Prunes with **both** `{selected, current}` retained so undo always survives.
    4. Atomically writes the chosen copy and mode to the destination.
- **Exact mode, durability & trust limits**:
  - **Zero-mode**: a file mode of `0000` falls back to `0644` on backup/restore so copies remain readable.
  - **Mode-only edits**: because backups are content-addressed by bytes, changing only file permissions without editing content does not create a separate version entry.
  - **Crash durability**: writes use atomic temp + file `fsync` + `rename`. Parent directory `fsync` is best-effort (many network/FUSE filesystems such as x20 do not guarantee dir sync semantics), and refused `chmod` (`EPERM`/`ENOTSUP`) emits a warning while keeping `0600`.
  - **Trust & permission model**: backups live inside `<home>/.sidera/backup/` (`0755` directories, source permission bits on copies) for trusted single-user or team-shared workspaces (such as shared network dirs); Sidera does not attempt multi-tenant isolation or kernel-level symlink TOCTOU locking.
