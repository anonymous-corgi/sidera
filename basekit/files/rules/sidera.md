# Sidera Knowledge Base

- Root (`{{ROOT_ID}}`): `{{ROOT_DIR}}`
- Binary: `{{SIDERA_BIN}}`
- Config: `{{CONFIG_FILE}}`
- Actor: `{{WORKER_ACTOR}}`

## Session Start

1. Sync shared proposals and refresh the local index (`sidera_discover` with `mode="sync_proposals"` or CLI):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --sync-proposals
```

2. Read the compact active document index (`sidera_catalog` with `view="index"` or CLI):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} catalog --view index
```

## Before Acting

Search existing knowledge before inventing a procedure (`sidera_recall` or CLI):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} recall --actor {{WORKER_ACTOR}} "<query>"
```

## After Every Task

Answer two questions:

1. **Update existing knowledge:** Did an existing document mislead you, miss a step, or lack a fact? Update it.
2. **Capture new knowledge:** Did you learn something reusable that no document covers? Add it.

Write or delete through Sidera's single write call (`sidera_write` or CLI) — pass target path, full new content (or `--delete` to remove an obsolete document), one-line summary, and `--base-sha` (SHA-256 of the bytes you read for an existing file; omit for a new file):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --content-file <file> --summary "<one line>" --base-sha <sha256>
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --delete --summary "<one line>" --base-sha <sha256>
```

For review-gated paths, optionally pass `--reason human_approved` (only when the human approved the change in this session) or `--reason high_confidence` (only when >90% certain).
On success the call returns `outcome`: `applied` (live immediately with snapshot for audit/revert), `waits_for_approval` (queued for maintenance review), or `waits_for_human` (protected/`human_only` path), plus optional `advisory_notes` (size caps and content checks are advisory signals for maintenance, never gates). A refusal exits non-zero on the CLI (or returns an MCP error) with nothing recorded.

## Guardrails

- Never edit files under `{{ROOT_DIR}}` directly.
- Protected / `human_only` paths (e.g. `rules/**`, `standards/**`) always go to the human as proposals and are never applied at once.
- The policy file (`{{POLICY_FILE}}`), `{{CONFIG_FILE}}`, and symlinks are never valid write targets.
- Details, deletes, reverts, curation, and feedback: `{{WORKER_SKILL_PATH}}`.
