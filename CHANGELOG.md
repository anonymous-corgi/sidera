# Changelog

## v0.6.1

- **x20-compatible backup publish**: publish content-addressed copies via atomic temp + `fsync` + `rename` (dropping `link(2)` which returns `EPERM` on x20 FUSE), with zero-write no-op checks, ownership-free `UtimesNano` bumps (with rename fallback), stale-mtime current-content prune protection, and SHA-256 verification on read.
- **Fast no-op scans**: cache `backup_sha16` on `knowledge_targets` and non-indexed/backup-only files in `backup_state` (schema `603`), skip redundant `EvalSymlinks` during parallel walks (`<= 1` `lstat` per file, `0` backup-dir `ReadDir`s within 24h verification interval), and add bounded `scan_workers` parallelism (default `16`).
- **Non-blocking reads**: verify steady-state RO opens with zero flock via WAL snapshots and isolate `<db>.scan.lock` from short `<db>.lock` apply transactions so `recall`, `catalog`, `history`, `doctor`, and `restore` never block on a running `discover`.
- **Auto-scan cadence & graph recompute ordering**: stamp `last_scan_at` at scan start and skip auto-scan ticks only when `< interval/2` (fixing 2× cadence drift); run graph recompute exclusively inside `discover` under `<db>.scan.lock`, guarded by a `scan_generation` counter so stale recomputes cannot overwrite newer commits and `recall`/`catalog` never re-read files when `links_computed` is absent.

## v0.6.0

- Clean-break rewrite of Sidera into a simple local SQLite FTS5 file index with race-free content-addressed plain-copy backups (`history`/`restore`), zero-regression search/ranking/catalog parity with v0.5, a streamlined CLI, and a 5-tool stdio MCP server.
