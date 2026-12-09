# Sidera Maintenance Session Wiring

Follow `{{MAINTENANCE_SKILL_PATH}}` in either continuous reactive mode (`sidera watch`) or on-demand passes.

## CLI (Recommended for Persistent Background `watch`)

```bash
export SIDERA_REQUIRE_CONFIG=1
{{SIDERA_BIN}} --config {{CONFIG_FILE}} watch --timeout 0
```

## Maintenance MCP Server

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} mcp --enable-resolve --actor {{MAINTENANCE_ACTOR}}
```

`--enable-resolve` adds `sidera_resolve` and `sidera_watch`, and unlocks curation writes, `dismiss`, `verified`, `clear_misleading`, and `compact_signals`.
Keep worker and maintenance MCP configs separate.
Human approvals always run on the CLI with `--actor {{HUMAN_ACTOR}} --allow-protected --apply-write` and pinned `--rev` / `--patch-sha`.
