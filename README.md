# Sidera

**Sidera** (`v0.6.2`) is a fast, local SQLite FTS5 file index with content-addressed plain-copy safety backups for AI agent workspaces.

Files under your configured roots are the source of truth. Agents edit files directly; Sidera keeps a rebuildable local search index (English + CJK trigram + link graph + version families + per-root `role_rules` + deterministic ranking) and snapshots changed files into plain copies for one-command undo/restore.

## Features

- **Zero-regression search & ranking**: Dual SQLite FTS5 (`unicode61` + `trigram`), CJK particle subrun segmentation, short-term `LIKE` fallback, exact filename / path matching, IDF-weighted query coverage, per-root `role_rules`, role priors, scope boosts, authority weights, inlink boosts, stateful freshness decay, skill sub-asset grouping, version family heuristics, and `--explain` score breakdowns. Every `recall` and `catalog` result identifies files by absolute filesystem `path` (with `root_id` as an attribute).
- **Catalog views**: `l0` (token-budgeted atlas showing roots with absolute paths, scopes, and targets), `index` (compact one-line-per-doc map with `--max-tokens`), `roots`, and `targets` (with `--changed-since 24h` / `7d`, which automatically implies `--view targets`).
- **Content-addressed safety backups**: Every `discover` (and background `mcp` auto-scan, including an immediate non-blocking scan at `sidera mcp` startup) snapshots regular non-binary files under each root (not bounded by the index depth limit of 5), skipping configured `exclude` globs, dot directories (e.g. `.git`), common VCS/build/vendor directories (`node_modules`, `vendor`, `dist`, `build`, `target`, `__pycache__`), and files over `max_file_bytes` (default 1 MiB) — see [Backup Design](docs/design.md#plain-copy-backup-design). Copies live at `<home>/.sidera/backup/<root_id>/<rel_path>/<sha16><ext>` (ordered by mtime, published atomically via temp + file `fsync` + `rename`, zero writes on unchanged files, pruned deterministically to `keep`; concurrent captures of identical bytes converge safely, while concurrent `restore` calls targeting the same file with different selectors are not serialized across processes and parent directory `fsync` errors are best-effort). Torn or corrupted existing copies (whose SHA-256 prefix does not match their filename) are repaired atomically on capture and skipped with a warning during `previous` selection. Inspect with `history <abs-path>` and undo with `restore <abs-path>` — both work directly from `sidera.yaml` and the backup store without needing the SQLite cache (`history --show previous` and `restore previous` select the same version; prefer sha prefixes over numeric indexes when auto-scan is active).
- **Safe rebuildable local cache**: SQLite WAL database defaults to `~/.local/share/sidera/<home-slug>-<sha8>-s604.db` on local disk (`statfs` refuses NFS/FUSE; the `-s604` suffix isolates default caches by schema generation). `history`, `restore`, and `doctor` never mutate root records; `recall` and `catalog` stay strictly read-only (`OpenReadOnly`) in steady state and never delete/rewrite root or target records on transient FS errors, while transparently running a guarded `discover` when the cache is missing, older-schema, unscanned, or its root config changed. Normal opens skip `PRAGMA quick_check` for fast startup (`doctor` and `discover --rebuild` run `PRAGMA quick_check`). Sidera never unlinks a database file; it verifies `PRAGMA application_id`, readable `user_version` (refusing newer schemas rather than dropping them), and `sidera_meta['home']` before any transactional in-place rebuild, refusing foreign files, legacy v0.5 DBs, other homes, and unreadable caches with an actionable error.
- **Minimal MCP server**: 5 stdio tools (`sidera_discover`, `sidera_recall`, `sidera_catalog`, `sidera_history`, `sidera_restore`), no auth/actor ceremony, optional background `auto_scan` (`0` disables; minimum `10s`) with one immediate non-blocking startup scan (bypassing the cadence throttle while skipping if a scan is already running). While any scan holds `<db>.scan.lock`, MCP `sidera_recall` and `sidera_catalog` serve the committed snapshot immediately with an `indexing_in_progress` note rather than blocking.

## Install

```bash
CGO_ENABLED=0 go build -trimpath -o ~/bin/sidera ./cmd/sidera
```

## Configuration (`<home>/sidera.yaml`)

```yaml
# `home` is optional (defaults to the directory containing sidera.yaml).
# `database` is optional (defaults to ~/.local/share/sidera/<home-slug>-<sha8>-s604.db).
roots:
  - id: llm-context
    path: llm-context
    default_role: skill
    exclude: ["evolution/**"]
  - id: korgi-workflow
    path: chatski-setting
    default_role: reference
    role_rules:
      - {glob: "runbooks/**", role: rule}
  - id: korgi-projects
    path: memory/projects
    default_role: reference
backup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 5m}
```

### Resolution Precedence

| Setting | Precedence (highest to lowest) |
| --- | --- |
| Config file | `--config` > `<--home>/sidera.yaml` > `SIDERA_CONFIG` > `<SIDERA_HOME>/sidera.yaml` > `<DefaultHome>/sidera.yaml` |
| Home directory | `--home` > `SIDERA_HOME` > `home:` in YAML (relative resolves against config dir) > directory containing `sidera.yaml` (or default home) |
| Database path | `SIDERA_DB` > `database:` in YAML > `~/.local/share/sidera/<home-slug>-<sha8>-s604.db` |

- `scan_workers` controls parallel filesystem walk/stat/hash/backup workers (default `16`, min `1`).
- Relative `roots[].path`, `backup.dir`, and `database` paths resolve against `home`.
- Root IDs must match `[A-Za-z0-9._-]+`; overlapping root paths are rejected.
- `backup.keep` must be `0` (disabled) or `>= 2` (default `10`) so restore undo always survives.
- `backup.auto_scan` must be `0` (disabled) or `>= 10s`.
- Omitted `backup` fields inherit their defaults independently (to disable backups, set `backup.keep: 0` or `backup.disabled: true`).
- If a previously indexed root yields 0 indexable files with no scan errors (for example, an unmounted share), `discover` warns and preserves existing entries; run `sidera discover --rebuild` to force removal.

## CLI Usage

```bash
sidera [--config PATH | --home DIR] [--json] <command>

# Bootstrap config (omits `home:` unless --home is passed, storing its absolute path) and initialize DB
sidera --home ~/my-kb init

# Scan roots, update index, capture backups (--rebuild recreates tables transactionally in place)
sidera discover [--rebuild]

# Search indexed files
sidera recall "deploy runbook" [--root ID] [--scope SCOPE] [--role ROLE] [--tag TAG] [--limit N] [--explain] [--json]

# Browse catalog views (--changed-since implies --view targets)
sidera catalog [--view l0|index|roots|targets] [--scope PREFIX] [--max-tokens N] [--changed-since 24h] [--json]

# Inspect and restore content-addressed plain-copy backups (absolute file path required)
sidera history /path/to/home/llm-context/skills/my_skill/SKILL.md [--show <index|sha-prefix|previous>]
sidera restore /path/to/home/llm-context/skills/my_skill/SKILL.md [<index|sha-prefix|previous>]

# Health check (including backup write check), MCP stdio server, and version
sidera doctor
sidera mcp
sidera version
```

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Internal / I/O error (including DB ownership/inspection refusal or failed restore capture) |
| `2` | Invalid input, flags, or config (including legacy v0.5 config keys or non-normalized paths) |
| `3` | Target or backup version not found |
| `75` | Temporary conflict: `discover` commit aborted after automatic retry due to concurrent config/schema/generation drift (re-run `sidera discover`) |

## MCP Server

Configure your MCP client to launch:

```json
{
  "command": "sidera",
  "args": ["--home", "/path/to/home", "mcp"]
}
```

Exposed tools (5):
1. `sidera_discover` — scan roots, update index, capture backups
2. `sidera_recall` — ranked full-text & path search (returns absolute `path` + `root_id`)
3. `sidera_catalog` — `l0`, `index`, `roots`, `targets` views (returns absolute `path` + `root_id`)
4. `sidera_history` — list or show backup copies for an absolute `path` (`<index|sha-prefix|previous>`)
5. `sidera_restore` — capture current file and restore a previous backup for an absolute `path`

## Go Library

```go
cfg, err := sidera.LoadConfig(sidera.LoadOptions{HomeDir: "/path/to/home"})
idx, err := sidera.Open(ctx, cfg)
defer idx.Close()
_, err = idx.Discover(ctx, sidera.DiscoverOptions{})
resp, err := idx.Recall(ctx, sidera.RecallRequest{Query: "deploy", Explain: true})
```

## Documentation

- [Design Overview](docs/design.md)
- [Migrating from v0.5](docs/migrating-from-0.5.md)
- [Example Configs](examples/configs/)
