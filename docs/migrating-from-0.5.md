# Migrating from Sidera v0.5.x to v0.6.0

Sidera v0.6.0 is a clean-break rewrite from a multi-subsystem guardian/proposal/memory server into a **simple local file index with plain-copy backups**.

All file indexing, frontmatter parsing, dual FTS5 (`unicode61` + `trigram`), CJK search, link/inlink graph, version families, skill sub-asset grouping, ranking, and catalog (`l0`, `index`, `roots`, `targets`) capabilities are preserved with golden parity.

## What Was Removed

- **Governance & write mediation**: `write`, `revert`, `resolve`, `watch`, `proposals`, `SIDERA-OWNERS`, policy files, cross-machine dir locks. AI agents edit files directly and rely on plain-copy backups (`history` / `restore`) for safety.
- **L1 memories & telemetry**: `record`, `reflect`, memories table, `recall_logs`, `target_stats`, usage signals.
- **Curation overlay**: `curation.yaml` and `discover curate` / `curation_history` are gone. Put metadata (`title`, `description`, `tags`, `aliases`, `role`, `scope`, `canonical_status`, `superseded_by`, `authority_weight`, `verified_at`) directly in file YAML frontmatter.
- **Other removed components**: HTTP `serve` daemon, auth tokens / `--actor` flags, external sources (`source_registry`), `check_drift`, `basekit` / `install-base`, SQLite migrations.

## Config Changes (`memory.yaml` -> `<home>/sidera.yaml`)

Legacy v0.5 keys (`write_roots`, `scan_roots`, `proposal_store`, `governance`, `lifecycle`, `curation`, `external_sources`) are rejected on load.

### Before (v0.5 `memory.yaml`)

```yaml
version: 1
database:
  path: ~/.local/share/sidera/korgi.db
governance:
  human_actors: [alice]
proposal_store:
  dir: /path/to/korgi/llm-context/evolution
write_roots:
  - id: llm-context
    path: /path/to/korgi/llm-context
    access_mode: read_write
    default_role: skill
    promotion_policy: guardian
scan_roots:
  - id: korgi-workflow
    path: /path/to/korgi/chatski-setting
    access_mode: scan_only
    default_role: reference
```

### After (v0.6 `<home>/sidera.yaml`)

```yaml
home: /path/to/korgi
database: ~/.local/share/sidera/korgi.db
roots:
  - {id: llm-context, path: llm-context, default_role: skill, exclude: ["evolution/**"]}
  - {id: korgi-workflow, path: chatski-setting, default_role: reference}
backup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 5m}
```

Key differences:
- Top-level `home` replaces repeated absolute prefixes; relative `roots[].path`, `backup.dir`, and `database` resolve against `home`.
- `write_roots` + `scan_roots` merge into a single `roots` list (`id`, `path`, `default_role`, `exclude`).
- `database` is a plain string path (still enforced on local disk).
- Config lookup order: `--config` / `SIDERA_CONFIG`, otherwise `<home>/sidera.yaml` where `<home>` comes from `--home` / `SIDERA_HOME` / default home.

## CLI & MCP Migration

| v0.5 | v0.6 |
| --- | --- |
| `sidera -c memory.yaml mcp --actor worker-1` | `sidera --home <home> mcp` |
| `sidera discover --presaturate` | `sidera discover` |
| `sidera recall --include targets "q"` | `sidera recall "q"` (add `--json` for JSON) |
| `sidera catalog --view index` | `sidera catalog --view index` |
| `sidera write` / `sidera revert` | Edit files directly; use `sidera history` / `sidera restore` to recover |
| MCP: 7–9 tools with `--enable-resolve` | MCP: 5 tools (`sidera_discover`, `sidera_recall`, `sidera_catalog`, `sidera_history`, `sidera_restore`) |

## Database Upgrade

v0.6.0 uses `PRAGMA user_version = 600` and treats SQLite as a rebuildable cache. On first open against an existing v0.5 database (`user_version = 7`), Sidera automatically drops and rebuilds the database file cleanly (or delete the old `.db` file manually and run `sidera discover`).

Need the old v0.5 codebase? It is archived at git tag `v0.5.0-legacy` / branch `legacy/v0.5`.
