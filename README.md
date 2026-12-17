# Sidera

**Sidera** (`v0.6.0`) is a fast, local SQLite FTS5 file index with plain-copy safety backups for AI agent workspaces.

Files under your configured roots are the source of truth. Agents edit files directly; Sidera keeps a rebuildable local search index (English + CJK trigram + link graph + version families + deterministic ranking) and snapshots changed files into plain copies for one-command undo/restore.

## Features

- **Zero-regression search & ranking**: Dual SQLite FTS5 (`unicode61` + `trigram`), CJK particle subrun segmentation, short-term `LIKE` fallback, exact filename / `root:path` matching, IDF-weighted query coverage, role priors, scope boosts, authority weights, inlink boosts, stateful freshness decay, skill sub-asset grouping, version family heuristics, and `--explain` score breakdowns.
- **Catalog views**: `l0` (token-budgeted atlas), `index` (compact one-line-per-doc map with `--max-tokens`), `roots`, and `targets` (with `--changed-since 24h` / `7d`).
- **Plain-copy safety backups**: Every `discover` (and background `mcp` auto-scan) copies changed text files into `<home>/.sidera/backup/<root_id>/<rel_path>/<ts>_<sha8><ext>` via temp + rename, pruning to `keep` copies (default 10). Inspect with `history`, undo with `restore`.
- **Rebuildable local cache**: SQLite WAL database stays on local disk (`statfs` refuses NFS/FUSE) and auto-rebuilds on schema mismatch or corruption.
- **Minimal MCP server**: 5 stdio tools (`sidera_discover`, `sidera_recall`, `sidera_catalog`, `sidera_history`, `sidera_restore`), no auth/actor ceremony, optional background `auto_scan`.

## Install

```bash
CGO_ENABLED=0 go build -trimpath -o ~/bin/sidera ./cmd/sidera
```

## Configuration (`<home>/sidera.yaml`)

```yaml
home: /google/data/rw/teams/payments-platform/bender/korgi
database: ~/.local/share/sidera/korgi.db
roots:
  - {id: llm-context, path: llm-context, default_role: skill, exclude: ["evolution/**"]}
  - {id: korgi-workflow, path: chatski-setting, default_role: reference}
  - {id: korgi-projects, path: memory/projects, default_role: reference}
backup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 5m}
```

- Relative `roots[].path`, `backup.dir`, and `database` paths resolve against `home`.
- Override home or config via `--home DIR`, `SIDERA_HOME`, `--config PATH`, or `SIDERA_CONFIG`.
- Set `backup.auto_scan: 0` to disable background scanning in `sidera mcp`.

## CLI Usage

```bash
sidera [--config PATH | --home DIR] [--json] <command>

# Bootstrap config and initialize DB
sidera --home ~/my-kb init

# Scan roots, update index, capture backups (--rebuild drops & recreates cache)
sidera discover [--rebuild]

# Search indexed files
sidera recall "deploy runbook" [--root ID] [--scope SCOPE] [--role ROLE] [--tag TAG] [--limit N] [--explain] [--json]

# Browse catalog views
sidera catalog --view l0|index|roots|targets [--scope PREFIX] [--max-tokens N] [--changed-since 24h] [--json]

# Inspect and restore plain-copy backups
sidera history llm-context:skills/my_skill/SKILL.md [--show <ts|sha8>]
sidera restore llm-context:skills/my_skill/SKILL.md [<ts|sha8>]

# Health check, MCP stdio server, and version
sidera doctor
sidera mcp
sidera version
```

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Internal / I/O error |
| `2` | Invalid input, flags, or config (including legacy v0.5 config keys) |
| `3` | Target or backup version not found |
| `5` | Conflict |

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
