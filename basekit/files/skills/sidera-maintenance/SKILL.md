---
name: sidera-maintenance
description: Run continuous reactive (watch-driven) or on-demand Sidera maintenance: doctor/drift checks, direct-apply & curation audit/revert, pending proposals, cross-machine signals, mirror recovery, and human digest.
---

# Sidera Maintenance

Run with actor `{{MAINTENANCE_ACTOR}}` (never pass a human actor or `--allow-protected`).
Over MCP: `{{SIDERA_BIN}} --config {{CONFIG_FILE}} mcp --enable-resolve --actor {{MAINTENANCE_ACTOR}}`.
Maintenance sessions can also edit, reorganize, or delete non-protected documents directly via `sidera write` (`--delete`) and revert any non-human apply.

## 0. Continuous Reactive Mode (`sidera watch`)

Calling `watch` without `--cursor` starts at the **present** (skipping earlier events). Always run one full pass of Steps 1–4 first (Steps 1–4 do not return a watch cursor), then call `watch` once without `--cursor` to capture the initial `next_cursor` and loop on `watch --cursor <next_cursor>`:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} watch --timeout 0
{{SIDERA_BIN}} --config {{CONFIG_FILE}} watch --cursor <cursor> --timeout 0
```

MCP: `sidera_watch` with `cursor` and bounded `timeout_seconds` (e.g., `55`).
On wake-up: sync (`discover --sync-proposals`), handle the returned events using Steps 2–4 below (if `retention_gap: true`, run a full pass of Steps 1–4), record `next_cursor`, and call `watch --cursor <next_cursor>` again.

## 1. Health, Sync & Drift Pre-Check

Verify DB integrity, store availability, and policy lint (`policy_errors` and `policy_warnings`):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} doctor
```

If `doctor` reports a damaged or intentionally replaced `.sidera-store.json` marker, repair/rebind it explicitly after verifying the store mount:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --repair-store-marker --actor {{MAINTENANCE_ACTOR}}
```

Then sync proposals and check drift (note: `discover --check-drift` exits **0** even when drift is present — always inspect `drifted_count` and `drift[]` in JSON):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --sync-proposals
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --check-drift --untracked
```

MCP: `sidera_discover` (`mode="sync_proposals"`, then `mode="check_drift"`, `include_untracked=true`).
Stop and report to the human on unexpected out-of-band edits. If a killed `sidera write` left a modified or deleted document on disk with no DB record, drift reports it as `modified` or `missing` and `<proposal_store>/snapshots/<proposal_id>--rev<N>.json` (with empty `applied_at`) holds the pre-write `pre_content_b64` + `pre_sha` — decode `pre_content_b64` to restore the file if needed, remove abandoned uncommitted mirrors once resolved, or inspect and accept the edit after human confirmation:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --actor {{MAINTENANCE_ACTOR}}
```

## 2. Audit Direct-Applied Updates & Worker Curation

List updates applied directly since the previous check (or omit `--since` on first pass):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task direct_applies --since <RFC3339>
```

MCP: `sidera_reflect` (`mode="diagnose"`, `tasks=["direct_applies"]`, `since="<RFC3339>"`).
Prioritize entries with `advisory_notes` (large diffs, secret/PII/injection hints), `unattributed: true`, or `change_kind: "delete"`; check `meta.direct_applies_source` for store-fallback warnings.
Revert wrong updates **newest first** (when `has_later_update` is true, revert the newer update on that file first):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --revert --actor {{MAINTENANCE_ACTOR}} --reason "<why>"
```

MCP: `sidera_resolve` (`proposal_id`, `decision="revert"`, `reason`).

Audit recent cross-machine curation edits and restore any bad curation entry in one step (restoring an older change replaces the whole entry with its state before that change — rolling back later edits to other fields on that entry, while recording the previous state in the new `restore` record so the restore itself can be undone):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} catalog --view curation_history --limit 50
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover curate --actor {{MAINTENANCE_ACTOR}} --restore <change_id>
```

MCP: `sidera_catalog` (`view="curation_history"`, `limit=50`) and `sidera_discover` (`mode="restore_curation"`, `restore_change_id="<change_id>"`). Note: peer machines see new curation aliases/summaries in local recall after running bare `sidera discover` (`discover --sync-proposals` syncs proposals and file changes, not `curation.yaml`).

## 3. Review Pending Proposals

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task pending_proposals
```

MCP: `sidera_reflect` (`mode="diagnose"`, `tasks=["pending_proposals"]`).

- **`awaiting_human` is true**: Never approve. If `awaiting_human_reason` cites a leftover snapshot mirror (`mirror: <path>`), inspect the target file against the mirror's `pre_sha` and `post_sha` and escalate to the human (restore `pre_content_b64` only when disk equals `post_sha`; otherwise inspect before moving the mirror aside). Otherwise reject invalid items with a reason, or leave valid items open and include this exact human command in the digest:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --allow-protected --apply-write --rev <N> --patch-sha <SHA> --actor {{HUMAN_ACTOR}}
```

- **`awaiting_human` is false**:
  1. Read the target file in full and verify every claim against authoritative sources.
  2. Record `patch_rev` (`<N>`) and `patch_sha` (`<SHA>`), then run the pinned dry run:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --apply-write --dry-run --rev <N> --patch-sha <SHA> --actor {{MAINTENANCE_ACTOR}}
```

  3. If the target diverged from `base_sha` and a context merge is safe, preview with `--allow-fuzzy --dry-run` first, verify `meta.preview_diff`, then apply pinned with `--expect-post-sha <preview_post_sha>`:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --apply-write --allow-fuzzy --dry-run --rev <N> --patch-sha <SHA> --actor {{MAINTENANCE_ACTOR}}
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --apply-write --allow-fuzzy --expect-post-sha <SHA256> --rev <N> --patch-sha <SHA> --actor {{MAINTENANCE_ACTOR}} --reason "<what you verified>"
```

  4. Otherwise apply or reject:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --apply-write --rev <N> --patch-sha <SHA> --actor {{MAINTENANCE_ACTOR}} --reason "<what you verified>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --reject --actor {{MAINTENANCE_ACTOR}} --reason "<why>"
```

MCP: `sidera_resolve` (`proposal_id`, `decision`, `dry_run`, `apply_write`, `allow_fuzzy`, `expected_post_sha`, `expected_patch_rev`, `expected_patch_sha`, `reason`).

## 4. Health & Cross-Machine Signals

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task shared_signals,unenriched_targets,version_conflicts,stale_stateful,curation_anomalies,search_telemetry
```

Inspect BOTH raw (`shared_signals.zero_hit_queries`, `shared_signals.misleading_feedback`) AND compacted (`shared_signals.folded_queries`, `shared_signals.folded_targets`) signals from all machines.
For a zero-hit query answered by an existing document, add an alias with `--add-alias` (preserving existing curated and front-matter aliases) and verify with `--skip-telemetry`:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover curate --actor {{MAINTENANCE_ACTOR}} --root-id {{ROOT_ID}} --rel-path <rel_path> --enriched-summary "<one sentence>" --add-alias "<alias>" --mark-enriched
{{SIDERA_BIN}} --config {{CONFIG_FILE}} recall "<query>" --skip-telemetry
```

Clear handled signals and periodically fold old signal JSONL files into summary counts (maintenance runs `compact-signals` periodically; it also prunes event shards older than 7 days even when no signal files exist and sweeps stale lock temp files):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{MAINTENANCE_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal clear_misleading --note "<fix>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect dismiss --actor {{MAINTENANCE_ACTOR}} --kind zero_hit_query --key "<query>" --reason "<why>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect compact-signals --actor {{MAINTENANCE_ACTOR}}
```

MCP: `sidera_discover` (`mode="upsert_target"`, `root_id`, `rel_path`, `enriched_summary`, `add_aliases`, `mark_enriched`), `sidera_recall` (`skip_telemetry=true`), `sidera_reflect` (`mode="feedback"`, `mode="dismiss"`, `mode="compact_signals"`).

## 5. Digest for the Human

Summarize:
- **Direct applies & curation audited**: count checked, `advisory_notes` reviewed, reverted proposal IDs or restored curation `change_id`s.
- **Proposals resolved**: applied (`proposal_id`, target, `snapshot_id`, revert command) and rejected (reason).
- **Signals & health**: `misleading` feedback fixed, aliases added, repeated zero-hit queries (raw + folded) as new-doc candidates.
- **Awaiting human**: `proposal_id`, target, assessment, and exact pinned human command.
