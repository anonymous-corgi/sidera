---
name: sidera-worker
description: Search before writing, add/update/delete shared Sidera documents via sidera write, revert non-human changes, curate aliases/summaries, and record feedback.
---

# Sidera Worker

Use this skill to add, update, delete, revert, curate, or flag documents under `{{ROOT_DIR}}`.
Never edit files in `{{ROOT_DIR}}` directly.

## Actor Rule

Use `{{WORKER_ACTOR}}` so every edit, curation change, and feedback signal is clearly attributed.
Never use a human actor or a name containing `guardian` or `maintenance` (case-insensitive).
Over MCP, the actor comes from `sidera mcp --actor {{WORKER_ACTOR}}`; `sidera_write` refuses any other per-call actor.

## Look Before Writing

Search existing documents first, and update an existing document instead of adding a duplicate:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} recall --actor {{WORKER_ACTOR}} "<query>"
```

MCP: `sidera_recall`.

Keep only verified, concise, non-obvious knowledge reusable across sessions.

## Add, Update, or Delete a Document

Use the single write call (`sidera write` or MCP `sidera_write`) with:

- `--actor {{WORKER_ACTOR}}` (MCP binds this from session `--actor`);
- `--target <rel_path>` (relative to `{{ROOT_DIR}}`, or `{{ROOT_ID}}:<rel_path>`);
- `--content-file <file>` or `--content "<text>"` for add/modify, OR `--delete` (`delete=true` in MCP) to remove an existing file;
- `--summary "<one line>"`;
- `--base-sha <sha256>` of the bytes read for an existing file (required for modify and delete; omit for a brand-new file);
- optional `--reason human_approved` (human approved in this session) or `--reason high_confidence` (>90% sure) for review-gated paths.

You do not write a diff, change kind, or risk class — the engine derives them from disk and policy.
Pass `--dry-run` (`dry_run=true` in MCP) to preview the exact outcome without writing:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --content-file <file> --summary "<one line>" --base-sha <sha256> --dry-run
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --content-file <file> --summary "<one line>" --base-sha <sha256>
{{SIDERA_BIN}} --config {{CONFIG_FILE}} write --actor {{WORKER_ACTOR}} --target <rel_path> --delete --summary "<one line>" --base-sha <sha256>
```

### Outcomes & Refusals

- **Non-zero CLI exit / MCP error (refused)**: Nothing was recorded. Fix the cause and retry; for a stale `base_sha`, re-read the file, reapply your edit, and pass the new SHA-256. Always refused: `deny: true` paths, the policy file, the config, Sidera's own files, excluded paths, and symlinks.
- **`applied`**: Live immediately with a pre-write snapshot (reversible in one step). Note `proposal_id`, `case`, `advisory_notes` (if any), and whether `writeback_pending` is true.
- **`waits_for_approval`**: Queued for Guardian maintenance review (explicit `require_review` path rule or `guardian_live_apply: false`). Note `proposal_id`.
- **`waits_for_human`**: Protected or `human_only` path. Report `proposal_id` to the human.

Size caps and content checks produce `advisory_notes` for the maintenance session; they never gate `write` or `resolve`.

## Revert a Non-Human Apply

If a write or delete you made (or another session's apply on an open/allowed path) was wrong, revert it in one step (human-applied and protected/`human_only` changes remain human-only):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --revert --actor {{WORKER_ACTOR}} --reason "<why>"
```

On review-gated paths where your policy accepts a declared reason, pass `--declared-reason human_approved` or `--declared-reason high_confidence`.
MCP: `sidera_revert` (`proposal_id`, `reason`, optional `declared_reason`, `dry_run`).

## Curate Aliases & Metadata (Reversible)

Named worker sessions can add search aliases, enrich summaries, or restore an earlier curation state (every change is logged in cross-machine `curation_history` for audit and undo):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover curate --actor {{WORKER_ACTOR}} --root-id {{ROOT_ID}} --rel-path <rel_path> --add-alias "<alias>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} catalog --view curation_history --limit 20
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover curate --actor {{WORKER_ACTOR}} --restore <change_id>
```

MCP: `sidera_discover` (`mode="upsert_target"` with `add_aliases` / `enriched_summary`, or `mode="restore_curation"` with `restore_change_id`) and `sidera_catalog` (`view="curation_history"`).
Use `--add-alias` (not `--alias`) when adding a term so existing curated aliases are preserved; front-matter `aliases` always remain active alongside curated aliases. Restoring an older change restores the full entry to its state before that change (later edits to other fields on the entry are captured in the new `restore` record so the restore itself is reversible). Peer machines pick up new curation aliases on their next bare `sidera discover` (not `discover --sync-proposals`).

## Making Documents Findable by Recall

- Use an indexed extension (`.md` preferred; `.mdx`, `.txt`, `.rst`, `.yaml`, `.yml`, `.toml`, `.json`).
- Add YAML front matter with `title` (or `name`) and a one-sentence `description` explaining when to use the document (shown in `catalog --view index`).
- Add `tags` and `aliases` for alternative terms teammates might search.
- Headings up to level 4 and the first ~16,000 characters of the body are indexed; put key facts early.

## Feedback After Using a Document

Record `adopted` after relying on a document, `verified` after re-checking a stateful document, `misleading` with evidence when a document looks wrong, or `clear_misleading` after fixing it:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{WORKER_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal adopted --note "<note>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{WORKER_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal misleading --note "<evidence>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{WORKER_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal verified --note "<checked>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{WORKER_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal clear_misleading --note "<fixed>"
```

MCP: `sidera_reflect` with `mode="feedback"`, `feedback={target_key, signal, note}`.

## Propose a Change Explicitly (Protected / Custom Diff)

Ordinary adds, updates, and deletes use `sidera write` (`--delete`). When you prefer to submit a unified diff proposal directly (for example on a `protected` path that requires human review), read the resulting `proposal.proposal_id` from the JSON response and report it to the human:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect propose --actor {{WORKER_ACTOR}} --kind file_patch --change-kind modify --target-ref {{ROOT_ID}}:rules/<file>.md --base-sha <sha256> --signature "modify:rules/<file>.md" --summary "<one line>" --rationale "<why>" --patch-file <diff_file>
```

MCP: `sidera_reflect` with `mode="propose"`, `proposal={kind, change_kind, target_ref, base_sha, signature, summary, rationale, patch}`.
