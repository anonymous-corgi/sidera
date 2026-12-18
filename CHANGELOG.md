# Changelog

## v0.6.2

- **Absolute paths only**: every `recall` and `catalog` view (`l0`, `index`, `roots`, `targets`; text, `--json`, and MCP) identifies files and roots by `path` (the absolute filesystem path), removing `target_key` and `rel_path` from output types while preserving `root_id` as an attribute (`parent_skill_path`, `superseded_by`, and `matched_subassets` also resolve to absolute paths). `history` and `restore` (CLI and MCP `path` parameter) now take an absolute path, map it to `(root, rel)` internally via longest-prefix match against configured roots without dereferencing leaf symlinks, reject legacy `root:rel` arguments with an actionable hint, and reject out-of-root paths. On-disk backup layout remains `<backup.dir>/<root_id>/<rel_path>/...`.
- **Symlinked home/root & read-only safety**: component-by-component symlink resolution fixes `ConfinedPath` when `backup.dir` does not yet exist under a symlinked ancestor; stores both resolved `abs_path` and configured `config_path` in `knowledge_roots` (schema `604`, plus `config_home` in `sidera_meta`); never deletes targets or rewrites `abs_path` on transient `stat`/`readdir`/`EvalSymlinks` errors; read-only CLI commands (`recall`, `catalog`, `history`, `doctor`, and `restore`'s DB open) use `OpenReadOnly` (`mode=ro`) and never mutate root records.
- **Corrupt backup recovery & `previous` alignment**: capture treats an existing copy whose bytes do not hash to its `<sha16>` filename as absent and republishes it atomically via temp + `fsync` + `rename` (preserving refusal on true hash collisions); 24h verification validates newest-copy hashes; `restore` and `history --show previous` share one selection rule (newest intact copy differing from the live file) and skip corrupted copies with a warning.
- **Discover commit guard & schema safety**: `discover` snapshots `user_version`, `scan_generation`, and active roots (`abs_path` + `config_hash`) in one consistent RO transaction at scan start and aborts the commit transaction with zero writes and a retryable warning (`status: "aborted"`) if any changed mid-scan; a newer on-disk `user_version` than the binary is refused rather than dropped.
- **Immediate MCP startup scan**: `sidera mcp` runs one non-blocking `discover` immediately at startup (serving tool calls concurrently) before entering the `backup.auto_scan` ticker cadence.
- **Fast DB open**: removed `PRAGMA quick_check` from normal `Open` / `OpenReadOnly` (keeping it in `doctor` and `discover --rebuild`), cutting open latency on large caches dramatically.

## v0.6.1

- **x20-compatible backup publish**: publish content-addressed copies via atomic temp + `fsync` + `rename` (dropping `link(2)` which returns `EPERM` on x20 FUSE), with zero-write no-op checks, ownership-free `UtimesNano` bumps (with rename fallback), stale-mtime current-content prune protection, and SHA-256 verification on read.
- **Fast no-op scans**: cache `backup_sha16` on `knowledge_targets` and non-indexed/backup-only files in `backup_state` (schema `603`), skip redundant `EvalSymlinks` during parallel walks (`<= 1` `lstat` per file, `0` backup-dir `ReadDir`s within 24h verification interval), and add bounded `scan_workers` parallelism (default `16`).
- **Non-blocking reads**: verify steady-state RO opens with zero flock via WAL snapshots and isolate `<db>.scan.lock` from short `<db>.lock` apply transactions so `recall`, `catalog`, `history`, `doctor`, and `restore` never block on a running `discover`.
- **Auto-scan cadence & graph recompute ordering**: stamp `last_scan_at` at scan start and skip auto-scan ticks only when `< interval/2` (fixing 2× cadence drift); run graph recompute exclusively inside `discover` under `<db>.scan.lock`, guarded by a `scan_generation` counter so stale recomputes cannot overwrite newer commits and `recall`/`catalog` never re-read files when `links_computed` is absent.

## v0.6.0

- Clean-break rewrite of Sidera into a simple local SQLite FTS5 file index with race-free content-addressed plain-copy backups (`history`/`restore`), zero-regression search/ranking/catalog parity with v0.5, a streamlined CLI, and a 5-tool stdio MCP server.
