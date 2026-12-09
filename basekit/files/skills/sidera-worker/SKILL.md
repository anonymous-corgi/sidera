---
name: sidera-worker
description: Search before writing, add or update shared Sidera documents via sidera write, record feedback, and propose deletes.
---

# Sidera Worker

Use this skill to add, update, flag, or propose deletion of documents under `{{ROOT_DIR}}`.
Never edit files in `{{ROOT_DIR}}` directly.

## Actor Rule

Use `{{WORKER_ACTOR}}`.
Never use an empty actor, a default (`cli`, `mcp`, `http`, `agent`, `default`), a human actor, or a name containing `guardian` or `maintenance` (case-insensitive).
Over MCP, the actor comes from `sidera mcp --actor {{WORKER_ACTOR}}`; `sidera_write` refuses any other per-call actor.

## Look Before Writing

Search existing documents first, and update an existing document instead of adding a duplicate:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} recall --actor {{WORKER_ACTOR}} "<query>"
```

MCP: `sidera_recall`.

Keep only verified, concise, non-obvious knowledge reusable across sessions.

## Add or Update a Document

Use the single write call (`sidera write` or MCP `sidera_write`) with:

- `--actor {{WORKER_ACTOR}}` (MCP binds this from session `--actor`);
- `--target <rel_path>` (relative to `{{ROOT_DIR}}`, or `{{ROOT_ID}}:<rel_path>`);
- `--content-file <file>` or `--content "<text>"` (full new content; never empty; cannot delete);
- `--summary "<one line>"`;
- `--base-sha <sha256>` of the bytes read for an existing file (omit for a brand-new file);
- optional `--reason human_approved` (human approved in this session) or `--reason high_confidence` (>90% sure) for review-gated paths.

You do not write a diff, change kind, or risk class — the engine derives them from disk and policy.
Pass `--dry-run` (`dry_run=true` in MCP) to preview the exact outcome without writing:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --content-file <file> --summary "<one line>" --base-sha <sha256> --dry-run
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --content-file <file> --summary "<one line>" --base-sha <sha256>
```

### Outcomes

- **refused**: Nothing was recorded. Fix the cause and retry; for a stale `base_sha`, re-read the file, reapply your edit, and pass the new SHA-256. Always refused: `deny: true` paths, the policy file, the config, Sidera's own files, excluded paths, and symlinks.
- **applied**: Live immediately with a pre-write snapshot (background maintenance audits and can revert). Note `proposal_id`, `case`, and whether `writeback_pending` is true.
- **waits_for_approval**: Queued for Guardian maintenance review (review-gated path or diff/removed-lines cap exceeded). Note `proposal_id`.
- **waits_for_human**: Protected or `human_only` path. Report `proposal_id` to the human.

## Making Documents Findable by Recall

- Use an indexed extension (`.md` preferred; `.mdx`, `.txt`, `.rst`, `.yaml`, `.yml`, `.toml`, `.json`).
- Add YAML front matter with `title` (or `name`) and a one-sentence `description` explaining when to use the document (shown in `catalog --view index`).
- Add `tags` and `aliases` for alternative terms teammates might search.
- Headings up to level 4 and the first ~16,000 characters of the body are indexed; put key facts early.

## Feedback After Using a Document

Record `adopted` after relying on a document.
When a document looks wrong and you cannot fix it directly, record `misleading` with evidence; it propagates across machines to the maintenance session:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{WORKER_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal adopted --note "<note>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{WORKER_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal misleading --note "<evidence>"
```

MCP: `sidera_reflect` with `mode="feedback"`, `feedback={target_key, signal, note}`.

## Propose a Delete

Deletes never use `sidera write` and never apply at once.
Generate a delete diff, compute the file's SHA-256, and propose:

```bash
diff -u --label a/<rel_path> --label /dev/null {{ROOT_DIR}}/<rel_path> /dev/null > <diff_file>
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect propose --actor {{WORKER_ACTOR}} --kind file_patch --change-kind delete --target-ref {{ROOT_ID}}:<rel_path> --base-sha <sha256> --signature "delete:<rel_path>" --summary "<one line>" --rationale "<why>" --patch-file <diff_file>
```

MCP: `sidera_reflect` with `mode="propose"`, `proposal={kind, change_kind, target_ref, base_sha, signature, summary, rationale, patch}`.
Report the resulting `proposal_id` to the human.
