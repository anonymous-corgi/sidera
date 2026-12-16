# Sidera Maintenance Session Wiring

Follow `{{MAINTENANCE_SKILL_PATH}}` in either continuous reactive mode (`sidera watch`) or on-demand passes.

## CLI (Recommended for Persistent Background `watch`)

Starting `watch` without `--cursor` begins at the present (skipping earlier events). Run one initial sync + reflect pass first, then run `watch --timeout 0` to capture `next_cursor`, and loop on `--cursor <next_cursor>`:

```bash
export SIDERA_REQUIRE_CONFIG=1
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --sync-proposals
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task direct_applies,pending_proposals,shared_signals
{{SIDERA_BIN}} --config {{CONFIG_FILE}} watch --timeout 0
```

## Maintenance MCP Server

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} mcp --enable-resolve --actor {{MAINTENANCE_ACTOR}}
```

Worker MCP exposes 7 tools (`sidera_catalog`, `sidera_recall`, `sidera_record`, `sidera_discover`, `sidera_reflect`, `sidera_write`, `sidera_revert`).
`--enable-resolve` adds `sidera_resolve` (approve/reject/revert) and `sidera_watch` (9 tools total), and unlocks maintenance-only operations (`dismiss`, `compact_signals`, root registration/retirement, drift baseline acceptance, and store marker repair).
Keep worker and maintenance MCP configs separate.
Human approvals always run on the CLI with `--actor {{HUMAN_ACTOR}} --allow-protected --apply-write` and pinned `--rev` / `--patch-sha`.
