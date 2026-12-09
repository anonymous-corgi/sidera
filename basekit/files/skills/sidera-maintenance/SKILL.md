---
name: sidera-maintenance
description: Run continuous reactive (watch-driven) or on-demand Sidera maintenance: integrity/drift checks, direct-apply audit & revert, pending proposals, cross-machine signals, and human digest.
---

# Sidera Maintenance

Run with actor `{{MAINTENANCE_ACTOR}}` (never pass a human actor or `--allow-protected`).
Over MCP: `{{SIDERA_BIN}} --config {{CONFIG_FILE}} mcp --enable-resolve --actor {{MAINTENANCE_ACTOR}}`.

## 0. Continuous Reactive Mode (`sidera watch`)

For a persistent background maintenance session, block on `sidera watch` (zero token burn while idle; works across network mounts) and wake immediately when new direct applies, pending proposals, or cross-machine signals arrive:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} watch --cursor <cursor> --timeout 0
```

MCP: `sidera_watch` with `cursor` and bounded `timeout_seconds` (e.g., `55`).
On wake-up: sync (`discover --sync-proposals`), handle the returned events using Steps 2–4 below, record `next_cursor`, and call `watch --cursor <next_cursor>` again.

## 1. Integrity & Drift Pre-Check

Verify `{{POLICY_FILE}}`, `{{CONFIG_FILE}}`, and `{{SIDERA_BIN}}` against known checksums:

```bash
sha256sum -c {{HASHES_FILE}}
```

If this check fails, stop immediately and alert the human.
Then sync proposals and check drift:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --sync-proposals
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --check-drift --untracked
```

MCP: `sidera_discover` (`mode="sync_proposals"`, then `mode="check_drift"`, `include_untracked=true`).
Inspect `drifted_count` and `drift[]`. Stop and report to the human on unexpected out-of-band edits.
Accept out-of-band edits only after human confirmation:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover --actor {{MAINTENANCE_ACTOR}}
```

## 2. Audit Direct-Applied Updates

List updates applied directly since the previous check (or omit `--since` on first pass):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task direct_applies --since <RFC3339>
```

MCP: `sidera_reflect` (`mode="diagnose"`, `tasks=["direct_applies"]`, `since="<RFC3339>"`).
Spot-check each entry against disk and policy. Revert wrong updates **newest first** (when `has_later_update` is true, revert the newer update on that file first):

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --revert --actor {{MAINTENANCE_ACTOR}} --reason "<why>"
```

MCP: `sidera_resolve` (`proposal_id`, `decision="revert"`, `reason`).

## 3. Review Pending Proposals

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task pending_proposals
```

MCP: `sidera_reflect` (`mode="diagnose"`, `tasks=["pending_proposals"]`).

- **`awaiting_human` is true**: Never approve. Reject invalid items with a reason, or leave valid items open and include this exact human command in the digest:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --allow-protected --apply-write --rev <N> --patch-sha <SHA> --actor {{HUMAN_ACTOR}}
```

- **`awaiting_human` is false**:
  1. Read the target file in full and verify every claim against authoritative sources.
  2. Record `patch_rev` (`<N>`) and `patch_sha` (`<SHA>`), then run the pinned dry run:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --apply-write --dry-run --rev <N> --patch-sha <SHA> --actor {{MAINTENANCE_ACTOR}}
```

  3. Apply or reject:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --approve --apply-write --rev <N> --patch-sha <SHA> --actor {{MAINTENANCE_ACTOR}} --reason "<what you verified>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} resolve <id> --reject --actor {{MAINTENANCE_ACTOR}} --reason "<why>"
```

MCP: `sidera_resolve` (`proposal_id`, `decision`, `dry_run`, `apply_write`, `expected_patch_rev`, `expected_patch_sha`, `reason`).

## 4. Health & Cross-Machine Signals

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect --actor {{MAINTENANCE_ACTOR}} --task shared_signals,unenriched_targets,version_conflicts,stale_stateful,curation_anomalies,search_telemetry
```

Inspect `shared_signals.zero_hit_queries` and `shared_signals.misleading_feedback` from all machines.
For a zero-hit query answered by an existing document, add an alias and verify with `--skip-telemetry`:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} discover curate --actor {{MAINTENANCE_ACTOR}} --root-id {{ROOT_ID}} --rel-path <rel_path> --enriched-summary "<one sentence>" --alias "<alias>" --mark-enriched
{{SIDERA_BIN}} --config {{CONFIG_FILE}} recall "<query>" --skip-telemetry
```

Clear handled signals and periodically fold old signal JSONL files into summary counts:

```bash
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect feedback --actor {{MAINTENANCE_ACTOR}} --target-key {{ROOT_ID}}:<rel_path> --signal clear_misleading --note "<fix>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect dismiss --actor {{MAINTENANCE_ACTOR}} --kind zero_hit_query --key "<query>" --reason "<why>"
{{SIDERA_BIN}} --config {{CONFIG_FILE}} reflect compact-signals --actor {{MAINTENANCE_ACTOR}}
```

MCP: `sidera_discover` (`mode="upsert_target"`), `sidera_recall` (`skip_telemetry=true`), `sidera_reflect` (`mode="feedback"`, `mode="dismiss"`, `mode="compact_signals"`).

## 5. Digest for the Human

Summarize:
- **Direct applies audited**: count checked, issues found, reverted IDs.
- **Proposals resolved**: applied (`proposal_id`, target, `snapshot_id`, revert command) and rejected (reason).
- **Signals & health**: `misleading` feedback fixed, curation aliases added, repeated zero-hit queries as new-doc candidates.
- **Awaiting human**: `proposal_id`, target, assessment, and exact pinned human command.
