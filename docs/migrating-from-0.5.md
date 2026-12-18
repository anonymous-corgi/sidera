# Migrating from Sidera v0.5.x to v0.6.0

Sidera v0.6.0 is a clean-break rewrite from a multi-subsystem guardian/proposal/memory server into a **simple local file index with content-addressed plain-copy backups**.

All file indexing, frontmatter parsing, per-root `role_rules`, dual FTS5 (`unicode61` + `trigram`), CJK search, link/inlink graph, version families, skill sub-asset grouping, ranking, and catalog (`l0`, `index`, `roots`, `targets`) capabilities are preserved with golden parity.

## What Was Removed

- **Governance & write mediation**: `write`, `revert`, `resolve`, `watch`, `proposals`, `SIDERA-OWNERS`, policy files, cross-machine dir locks. AI agents edit files directly and rely on plain-copy backups (`history` / `restore`) for safety.
- **L1 memories & telemetry**: `record`, `reflect`, memories table, `recall_logs`, `target_stats`, usage signals.
- **Curation overlay**: `curation.yaml` and `discover curate` / `curation_history` are gone. Put metadata (`title`, `description`, `tags`, `aliases`, `role`, `scope`, `canonical_status`, `superseded_by`, `authority_weight`, `verified_at`) directly in file YAML frontmatter.
- **Other removed components**: HTTP `serve` daemon, auth tokens / `--actor` flags, external sources (`source_registry`), `check_drift`, `basekit` / `install-base`, SQLite migrations.

## Config Changes (`memory.yaml` -> `<home>/sidera.yaml`)

Legacy v0.5 keys (`write_roots`, `scan_roots`, `proposal_store`, `governance`, `lifecycle`, `curation`, `external_sources`, `version`, `server`, `search`, and mapping-typed `database:`) are rejected on load.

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
    role_rules:
      - glob: "runbooks/**"
        role: rule
```

### After (v0.6 `<home>/sidera.yaml`)

```yaml
# `home` is optional — omit it to default to the directory containing sidera.yaml.
# `database` is optional — omit it to default to ~/.local/share/sidera/<home-slug>-<sha8>-s604.db.
roots:
  - {id: llm-context, path: llm-context, default_role: skill, exclude: ["evolution/**"]}
  - id: korgi-workflow
    path: chatski-setting
    default_role: reference
    role_rules:
      - {glob: "runbooks/**", role: rule}
backup: {dir: .sidera/backup, keep: 10, max_file_bytes: 1048576, auto_scan: 5m}
```

Key differences:
- Top-level `home` is optional (`sidera init` omits `home:` unless `--home` is passed, in which case it stores the absolute path); relative `roots[].path`, `backup.dir`, and `database` resolve against `home`.
- `write_roots` + `scan_roots` merge into a single `roots` list (`id`, `path`, `default_role`, `exclude`, `role_rules`). Per-root `role_rules` (`glob`, `role`, `volatility`, `knowledge_kind`) is preserved unchanged.
- `database` is a plain string path (optional; defaults to `~/.local/share/sidera/<home-slug>-<sha8>-s604.db`, enforced on local disk).
- `backup.keep` must be `0` (disabled) or `>= 2` (default `10`); `backup.auto_scan` must be `0` (disabled) or `>= 10s`. Copies are content-addressed (`<sha16><ext>`), ordered by `mtime`, and selected via 1-based index, `sha` prefix, or `previous`.
- Precedence:
  - Config file: `--config` > `<--home>/sidera.yaml` > `SIDERA_CONFIG` > `<SIDERA_HOME>/sidera.yaml` > `<DefaultHome>/sidera.yaml`
  - Home directory: `--home` > `SIDERA_HOME` > `home:` in YAML (relative resolves against config dir) > directory containing `sidera.yaml` (or default home)
  - Database path: `SIDERA_DB` > `database:` in YAML > `~/.local/share/sidera/<home-slug>-<sha8>-s604.db`

## CLI & MCP Migration

| v0.5 | v0.6 |
| --- | --- |
| `sidera -c memory.yaml mcp --actor worker-1` | `sidera --home <home> mcp` |
| `sidera discover --presaturate` | `sidera discover` |
| `sidera recall --include targets "q"` | `sidera recall "q"` (add `--json` for JSON) |
| `sidera catalog --view index` | `sidera catalog --view index` (`--changed-since` implies `--view targets`) |
| `sidera write` / `sidera revert` | Edit files directly; use `sidera history <abs-path>` / `sidera restore <abs-path> [<index\|sha-prefix\|previous>]` |
| MCP: 7–9 tools with `--enable-resolve` | MCP: 5 tools (`sidera_discover`, `sidera_recall`, `sidera_catalog`, `sidera_history`, `sidera_restore`) |

## Database Upgrade

**Move your v0.5 SQLite database aside — v0.5 data is NOT migrated.**

v0.6.2 stamps its cache with `PRAGMA application_id = 0x53445241` (`"SDRA"`), `PRAGMA user_version = 604`, and `sidera_meta['home']`, and **never unlinks or overwrites** any legacy v0.5 database (`user_version < 600` without the v0.6 application ID), newer-schema database (`user_version > 604`), foreign file, or unrelated SQLite file. Also note that as of v0.6.2, all `recall`/`catalog` outputs use absolute `path` (dropping `target_key`/`rel_path`), and `history`/`restore` require absolute file paths (rejecting legacy `root:rel` syntax with a hint).

To upgrade cleanly:
1. Archive or move your old v0.5 `.db` file aside (if you ever need old v0.5 memories or curation logs, inspect that backup with the v0.5 binary or `sqlite3`).
2. Either omit `database:` in `sidera.yaml` to use the new per-home default (`~/.local/share/sidera/<home-slug>-<sha8>-s604.db`), or point `database:` at a new path.
3. Run `sidera discover` to build the fresh v0.6 index cache.

Need the old v0.5 codebase? It is archived at git tag `v0.5.0-legacy` / branch `legacy/v0.5`.
