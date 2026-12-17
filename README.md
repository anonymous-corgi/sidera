# Sidera

**Sidera** (`v0.6.0`) is a fast, local SQLite FTS5 file index with plain-copy safety backups for AI agent workspaces.

Files under your configured roots are the source of truth. Agents edit files directly; Sidera keeps a rebuildable local search index (English + CJK trigram + link graph + version families + per-root `role_rules` + deterministic ranking) and snapshots changed files into plain copies for one-command undo/restore.

## Features

- **Zero-regression search & ranking**: Dual SQLite FTS5 (`unicode61` + `trigram`), CJK particle subrun segmentation, short-term `LIKE` fallback, exact filename / `root:path` matching, IDF-weighted query coverage, per-root `role_rules`, role priors, scope boosts, authority weights, inlink boosts, stateful freshness decay, skill sub-asset grouping, version family heuristics, and `--explain` score breakdowns.
- **Catalog views**: `l0` (token-budgeted atlas), `index` (compact one-line-per-doc map with `--max-tokens`), `roots`, and `targets` (with `--changed-since 24h` / `7d`, which automatically implies `--view targets`).
- **Plain-copy safety backups**: Every `discover` (and background `mcp` auto-scan) backs up every regular non-binary, non-excluded file under each root (not bounded by the index depth limit of 5) up to `max_file_bytes` (default 1 MiB) into `<home>/.sidera/backup/<root_id>/<rel_path>/<ts>_<sha8><ext>` via temp + rename, collapsing adjacent duplicates and pruning to `keep` copies (default 10). Inspect with `history`, undo with `restore`.
- **Safe rebuildable local cache**: SQLite WAL database defaults to `~/.local/share/sidera/<home-slug>-<sha8>.db` on local disk (`statfs` refuses NFS/FUSE). Sidera stamps `PRAGMA application_id` and records the home path so it never touches foreign files, unrelated SQLite DBs, legacy v0.5 DBs, or another home's cache; `sidera discover --rebuild` recreates a corrupted Sidera cache.
- **Minimal MCP server**: 5 stdio tools (`sidera_discover`, `sidera_recall`, `sidera_catalog`, `sidera_history`, `sidera_restore`), no auth/actor ceremony, optional background `auto_scan` (`0` disables; minimum `10s`).

## Install

```bash
CGO_ENABLED=0 go build -trimpath -o ~/bin/sidera ./cmd/sidera
```

## Configuration (`<home>/sidera.yaml`)

```yaml
# `home` is optional (defaults to the directory containing sidera.yaml).
# `database` is optional (defaults to ~/.local/share/sidera/<home-slug>-<sha8>.db).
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
| Home directory | `--home` > `SIDERA_HOME` > `home:` in YAML > directory containing `sidera.yaml` (or default home) |
| Database path | `SIDERA_DB` > `database:` in YAML > `~/.local/share/sidera/<home-slug>-<sha8>.db` |

- Relative `roots[].path`, `backup.dir`, and `database` paths resolve against `home`.
- Root IDs must match `[A-Za-z0-9._-]+`; overlapping root paths are rejected.
- `backup.auto_scan` must be `0` (disabled) or `>= 10s`.
- Omitted `backup` fields inherit their defaults independently (to disable backups, set `backup.keep: 0` or `backup.disabled: true`).
- If a previously indexed root yields 0 indexable files with no scan errors (for example, an unmounted share), `discover` warns and preserves existing entries; run `sidera discover --rebuild` to force removal.

## CLI Usage

```bash
sidera [--config PATH | --home DIR] [--json] <command>

# Bootstrap config (omits `home:` unless --home is passed) and initialize DB
sidera --home ~/my-kb init

# Scan roots, update index, capture backups (--rebuild drops & recreates cache)
sidera discover [--rebuild]

# Search indexed files
sidera recall "deploy runbook" [--root ID] [--scope SCOPE] [--role ROLE] [--tag TAG] [--limit N] [--explain] [--json]

# Browse catalog views (--changed-since implies --view targets)
sidera catalog [--view l0|index|roots|targets] [--scope PREFIX] [--max-tokens N] [--changed-since 24h] [--json]

# Inspect and restore plain-copy backups
sidera history llm-context:skills/my_skill/SKILL.md [--show <ts|sha8>]
sidera restore llm-context:skills/my_skill/SKILL.md [<ts|sha8>]

# Health check (including backup write check), MCP stdio server, and version
sidera doctor
sidera mcp
sidera version
```

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Internal / I/O error (including DB ownership/corruption refusal or failed restore capture) |
| `2` | Invalid input, flags, or config (including legacy v0.5 config keys) |
| `3` | Target or backup version not found |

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
2. `sidera_recall` — ranked full-text & path search
3. `sidera_catalog` — `l0`, `index`, `roots`, `targets` views
4. `sidera_history` — list or show backup copies
5. `sidera_restore` — capture current file and restore a previous backup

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
