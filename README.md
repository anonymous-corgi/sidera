# Sidera

**Host-agnostic, federated agent memory & knowledge atlas in a single static Go binary.**

Sidera (*Latin: stars / constellations*) gives AI agents, coding assistants, self-evolving agent frameworks, and automation workflows (such as n8n) durable, structured, searchable memory backed by embedded SQLite (`WAL` + `JSONB` + `FTS5` with CJK `trigram` support)—with **zero external databases, zero hardcoded workspace paths, and zero required LLM API keys**.

---

## Core Philosophy

1. **Blank-Slate Cold Start & Presaturate Litmus Test:** Sidera ships empty with zero hardcoded directory conventions. Bootstrap any workspace on Day 1 via `Discover(mode="presaturate")` using the exact same discovery pipeline that tracks organic growth months later.
2. **Two Explicit Directory Categories:** Separates read-only `scan_roots` (where existing repos, notes, and docs live) from `write_roots` (where distilled skills, rules, and knowledge live).
3. **Unified Atlas Over Everything:** Indexes **memories**, **host skills/rules/knowledge docs**, and **externally-managed task tables** (agent-created SQLite/CSV tables or n8n Data Tables) in one FTS5 + CJK `trigram` engine.
4. **Federated External Tables (Path B) & Optional Markdown SoT:** Agents, skills, and n8n own their own tables; Sidera registers their metadata and access hints. Optionally, `proposal_store` stores proposals (`proposals/<id>.md`), pre-write snapshot mirrors (`snapshots/<id>--rev<N>.json`), cross-machine usage signals (`signals/`), curation history (`curation-history/`), and reactive watch events (`events/`) on any synced volume, making `knowledge_targets` and `proposals` rebuildable from disk. **Recovery boundary:** L1 `memories` (including supersession history), `recall_logs`, `target_stats`, and `audit_events` live **only** in local `memory.db` and require regular SQLite backups (`VACUUM INTO` / `.backup`).
5. **Reversible Autonomy + Background Maintenance (Decision 9, Blocklist-First):**
   - Sidera is a shared memory and safe-change layer, not a supervision bottleneck. On `promotion_policy: guardian` roots (with `lifecycle.guardian_live_apply: true`), unmatched paths are **open for direct apply** (add, modify, and `write --delete`) with atomic per-target locking, pre-write snapshots, full audit records, and one-step `revert`.
   - Operators declare only exceptions in `policy_file`: `deny: true` (refused), `protected: true` / `human_only: true` (human approval required), or `require_review: true` (Guardian pre-review with optional `allow_actors` / `allow_declared_reasons`).
   - Diff size caps and content checks (secrets, PII, prompt-injection patterns) emit **`advisory_notes`** for the background maintenance session; they never gate `write` or `resolve`.
   - A continuous background **Guardian Maintenance Session** blocks on `sidera watch` (zero token burn while idle), audits `direct_applies` and `curation_history`, reviews `pending_proposals` and cross-machine `shared_signals`, and can edit/reorganize docs directly or revert any non-human apply.
6. **Go-First `Engine` API + Thin Wrappers:** One public Go interface (`pkg/memory.Engine`) with **8 orthogonal verbs** wrapped thinly by Stdio MCP, HTTP REST (`POST /v1/{verb}`), and CLI.

> **SQLite Placement & Multi-Host Shared-Store Contract:** Always keep `database.path` (`memory.db`) on **local disk**. SQLite WAL relies on shared memory and byte-range locks that are unsafe on network/FUSE filesystems (NFS, SMB/CIFS, FUSE, cloud-sync mounts). On Linux, Sidera resolves symlinks and checks `statfs` on startup, refusing network/FUSE mounts unless `--allow-network-fs` / `database.allow_network_fs: true` is explicitly set.
> Multi-host shared `proposal_store` writes coordinate via per-target atomic `mkdir` locks (`<store>/.locks/`, 20s lease renewed every ~6.6s, 30s default wait, backed-off waiter polling with cached 1s clock probes), per-target monotonic `op_seq` files (clock-skew-proof cross-machine operation ordering), `O_EXCL` snapshot mirrors, CAS Markdown write-backs, and `.sidera-store.json` identity markers.
> **Single-clock mount requirement for locks:** Lock lease expiry compares the mtime of `owner.json` against a probe file created in the same `.locks/` directory. This requires the shared mount to stamp file mtimes from a **single monotonic clock** (standard on NFS/SMB servers). Verify a mount by creating a temp file simultaneously from two hosts (`touch /mnt/store/.clock-a` and `touch /mnt/store/.clock-b`) and checking `stat -c '%Y %n'`: both mtimes should agree within ~1s even if client clocks differ. On a mount that stamps client wall-clock mtimes instead, a client lagging by >20s could have its live lock reclaimed early (Sidera's pre-write `VerifyOwnership()` still catches it before writing), and a client ahead of wall-clock extends a crashed lock by its clock lead plus 20s.

---

## The 8 Orthogonal Verbs

| Layer | Read / Diagnose (Safe) | Write / Execute |
| :--- | :--- | :--- |
| **1. World Atlas (L0)** | **`Catalog`** — `l0`, `index` (`--max-tokens`), `roots`, `targets`, `sources`, `proposals`, `curation_history`, `audit` | **`Discover`** — `register_root`, `retire_root`, `presaturate`, `upsert_target` / `curate` (`--add-alias`, `--restore`), `check_drift`, `sync_proposals`, `repair_store_marker`, `register_source` |
| **2. Core Memory (L1/L2)** | **`Recall`** — Unified FTS5/CJK search across memories + targets + sources, historical version lookup (`as_of`), bounded (`<= 200ms`) zero-hit signal flush | **`Record`** — 4-way admission (`ADD / REINFORCE / SUPERSEDE / NOOP`), `override`, `pin`, `archive`, `restore`, atomic `batch` |
| **3. Evolution & Reactive Loop** | **`Reflect`** — Read-only diagnostics (`diagnose`, 14 validated tasks incl. `direct_applies` & `shared_signals`), `propose`, `feedback` (`adopted`, `misleading`, `verified`, `clear_misleading`), `dismiss`, `compact_signals` | **`Write`** — Single-call add/modify/`--delete` with Myers multi-hunk diff, exact-byte support (including non-UTF-8), `base_sha` guard, policy routing, and pre-write snapshot · **`Resolve`** — Approve/reject/revert proposals (`--rev`, `--patch-sha`, `--allow-fuzzy --expect-post-sha`, `--allow-protected`, `--revert`) · **`Watch`** — Blocking cursor-based reactive event stream (`<store>/events/`, 7-day retention, 8 shards/producer, explicit `retention_gap`) |

---

## Quick Start

### Build from Source (Go 1.27+, zero CGo)
```bash
go build -o sidera ./cmd/sidera
```

### 1. Initialize, Install Base Kit & Verify
```bash
./sidera init
./sidera install-base --out ~/.config/sidera/kit --root-dir ~/knowledge-base --config-file ~/.config/sidera/memory.yaml
./sidera doctor
./sidera discover --presaturate ~/my-workspace --access-mode scan_only
./sidera catalog --view index
```
`install-base` writes versioned base rules, worker/maintenance skills, starter policy, and CLI/MCP wiring outside `--root-dir` (refusing `--out` inside `--root-dir`, and refusing to overwrite modified files unless `--force` is passed).

### 2. Record & Recall Memories (English + CJK)
```bash
./sidera record --scope domain:shopping --title "Jacket sizing" \
  --summary "Brand X Medium sleeves run short; choose Large next time." --tag clothes --tag sizing

./sidera recall "Jacket sizing" --payload
```
Zero-hit `recall` and `reflect feedback` calls buffer cross-machine signals in local SQLite first and bound immediate shared-store flushes to **`<= 200ms`**; any signals deferred by a slow or offline store flush once on the next `discover --sync-proposals` and wake blocked watchers.

### 3. Governed Document Writes, Deletes, Watch & One-Step Revert
```bash
# Sync shared Markdown proposals, snapshot mirrors, and target index
./sidera discover --sync-proposals

# Add, update, or delete a document through one unified write call
./sidera write --actor worker-1 --target docs/guide.md \
  --content-file guide.md --summary "Clarify retry backoff" --base-sha <sha256> --dry-run
./sidera write --actor worker-1 --target docs/guide.md \
  --content-file guide.md --summary "Clarify retry backoff" --base-sha <sha256>
./sidera write --actor worker-1 --target docs/obsolete.md \
  --delete --summary "Remove retired playbook" --base-sha <sha256>

# Roll back any non-human apply in one step (workers can revert open/allowed paths;
# human-applied and protected/human_only paths stay human-only)
./sidera resolve P-20261129-doc-fix --revert --actor worker-1 --reason "Revert unintended edit"
./sidera revert P-20261129-doc-fix --actor guardian-agent --reason "Reverted during audit"

# Block in a background maintenance session until new writes/proposals/signals arrive
./sidera watch --timeout 0
./sidera watch --cursor <next_cursor> --timeout 0

# Preview and apply a queued proposal (pin --rev and --patch-sha from `sidera reflect`)
./sidera resolve P-20261129-rule-fix --approve --allow-protected --apply-write --dry-run \
  --rev 1 --patch-sha <patch_sha> --actor your-handle
./sidera resolve P-20261129-rule-fix --approve --allow-protected --apply-write \
  --rev 1 --patch-sha <patch_sha> --actor your-handle
```
*(Live writes on guardian roots are disabled by default via `lifecycle.guardian_live_apply: false`. Set `SIDERA_REQUIRE_CONFIG=1` in automation to fail closed if no `memory.yaml` is loaded. All relative paths in `memory.yaml` resolve against `memory.yaml`'s directory.)*

### 4. Guardian Mode Governance & Policy Rules
1. Start from [examples/configs/guardian.yaml](examples/configs/guardian.yaml) and [examples/policies/guardian-policy.yaml](examples/policies/guardian-policy.yaml) (or the template installed by `sidera install-base`).
2. Add your human operator identity under `governance.human_actors` (inverted default: only listed actors count as human; never export a human identity in `SIDERA_ACTOR`).
3. **Blocklist-first `policy_file`:** Unmatched paths under a guardian root are open for direct apply (including `--delete`). List only exceptions: `deny: true`, `protected: true` / `human_only: true`, or `require_review: true` (with optional `allow_actors` and `allow_declared_reasons: [human_approved, high_confidence]`).
   - **Overlapping `require_review` rules:** An actor or reason must satisfy *every* matching review-requiring rule (glob intersection, e.g. `team-*` + `team-alpha` allows `team-alpha`). Use either per-directory `require_review` rules without a general rule (Layout A) or a general pattern rule plus narrower per-directory rules (Layout B). `sidera doctor` reports `policy_warnings` if any rule cancels another rule's allow list or sets an allow list without `require_review: true`.
   - **Advisory caps & content checks:** `max_diff_lines*` / `max_removed_lines*` and secret/PII/prompt-injection checks emit `advisory_notes` on `write`, `direct_applies`, proposals, and `watch` events without blocking execution.
   - **Upgrade note (existing policies):** Unmatched paths are open by default and deletes are no longer built-in `human_only`; add `risk_classes.delete: {human_only: true}` + `change_kind_floors.delete: delete` (or `deny`/`require_review` rules) explicitly if you want human-only deletes or gated paths.
4. Run `sidera doctor` to verify DB health, resolved paths, `policy_errors`, and `policy_warnings`, then set `lifecycle.guardian_live_apply: true`.
5. Keep `curation.file` versioned as your durable Tier 0 overlay (serialized across DBs and hosts via `.sidera-curation.yaml.lockdir`). Named worker sessions can add aliases (`discover curate --add-alias ...`, preserving existing curated and live front-matter aliases) and enrich summaries; every curation change (including `reflect feedback --signal verified`) is logged in `catalog --view curation_history` (buffering locally if the store is temporarily busy/away) and reversible via `discover curate --restore <change_id>`. Note: restoring an older change restores the full entry to its state before that change (rolling back later edits to other fields on that entry, which are preserved in the new `restore` record so the restore itself is reversible). Peer machines see new curation aliases in local recall after running bare `sidera discover` (`discover --sync-proposals` syncs proposals and file changes, not `curation.yaml`).
6. Follow [examples/prompts/maintenance-session.md](examples/prompts/maintenance-session.md) or the installed `sidera-maintenance` skill.

### 5. Connect to an MCP Client (Antigravity / Claude Code / Cursor)
```json
{
  "mcpServers": {
    "sidera": {
      "command": "/path/to/sidera",
      "args": ["mcp", "--config", "/path/to/memory.yaml", "--actor", "worker-1"]
    }
  }
}
```
- **Worker MCP (default, 7 tools):** `sidera_catalog`, `sidera_recall`, `sidera_record`, `sidera_discover`, `sidera_reflect`, `sidera_write`, and `sidera_revert`. Named worker sessions can write/delete/revert open paths, curate with reversible `curation_history`, and record `adopted`/`misleading`/`verified`/`clear_misleading` feedback. Approval/rejection (`sidera_resolve`), `sidera_watch`, `dismiss`, `compact_signals`, root lifecycle, drift baseline acceptance, and store marker repair remain restricted.
- **Maintenance MCP (`--enable-resolve`, 9 tools):** Adds `sidera_resolve` and `sidera_watch` and unlocks maintenance-only operations. Per-call `governance.human_actors` identities are refused across all MCP tools; human approvals run on the CLI.

### 6. Run the HTTP REST API (for n8n & External Orchestrators)
```bash
export SIDERA_HTTP_TOKEN="your-secret-token"
export SIDERA_ADMIN_TOKEN="your-admin-token"   # Optional: binds /v1/resolve and admin mutations separately
./sidera serve --listen 127.0.0.1:8765 --worker-actor worker-1
```
All 8 verbs map 1:1 to `POST /v1/{catalog|recall|record|discover|reflect|write|resolve|watch}` plus `POST /v1/revert` (worker-accessible revert bound to the credential principal) and `GET /healthz` (exposing `version` and `commit`).
- **HTTP upgrade notes:** Actor identity on `/v1/write`, `/v1/revert`, and credential-bound `/v1/resolve` is bound to the authenticated credential (preventing actor spoofing). Without `--worker-actor` (`SIDERA_HTTP_WORKER_ACTOR`), `/v1/write` and `/v1/revert` run as `"http"` and reject requests naming any other actor with HTTP `403`. When using a single token with `--worker-actor`, `/v1/resolve` is also bound to that worker actor—set `SIDERA_ADMIN_TOKEN` (and optionally `--admin-actor`) for administrative approvals; worker tokens can call `/v1/revert` on non-human open or allowed paths. `reason: "human_approved"` behaves the same over HTTP as over CLI and MCP.

### 7. Store Identity Marker, Operator Recovery & Upgrade Notes
Every initialized shared `proposal_store` carries an atomically created `.sidera-store.json` (`store_id`). Behavior while the store is away, its marker is damaged, or its `store_id` mismatches:
- **Fail-closed (`exit 5`):** `write` (including `--dry-run`), `propose`, `resolve` (including `--dry-run`), `revert` (including `--dry-run`), `watch`, `curation.yaml` writes under `proposal_store.dir`, and `discover --sync-proposals` on a damaged marker, mismatched `store_id`, or missing marker while `proposals/` exists.
- **Graceful warning / fallback (`exit 0`):** `discover --sync-proposals` when BOTH `.sidera-store.json` and `proposals/` are missing (exits `0` with `meta.warnings`); `reflect --task shared_signals` (exits `0` with error recorded in `meta.section_errors`); `reflect --task direct_applies` (exits `0` falling back to local DB with `meta.direct_applies_source: "local_db_fallback"` and `meta.direct_applies_store_warning`); `catalog --view curation_history` (exits `0` returning locally buffered pending records with `meta.warning`).
- **Repairing or restoring across multiple DBs:** After restoring a backup store with a different `store_id`, or recreating a lost/damaged `.sidera-store.json` marker, run on **every DB** sharing that store (binding to a new `store_id` also clears that DB's `proposal_sync_cache`; refuses empty unmounted directories unless `--force` is passed):
  ```bash
  ./sidera --config /path/to/memory.yaml discover --repair-store-marker --actor guardian-agent
  ```
- **Signals, `watch`, `<store>/seq/`, compaction & half-done mirrors:**
  - **Signals (`0` store calls on `recall` / `feedback`):** Zero-hit `recall` and `reflect feedback` (`adopted`/`misleading`) buffer durably in local SQLite only (`0` store calls, `0` store fsyncs) and flush to `<store>/signals/` on the next `discover --sync-proposals` (if another session on the same DB is already flushing, newly buffered signals also wait for the next sync). `clear_misleading` scans uncompacted signal shard files read-only once to record causal `clears_signal_ids` (cost scales linearly with uncompacted signal files, kept small by `compact-signals`) and buffers locally without store writes.
  - **`watch` delivery semantics:** `Watch` deduplicates repeated `event_id`s across its recent cursor window (`128` IDs); after a crash mid-flush, callers maintaining long-lived state should still treat delivery as at-least-once and deduplicate by `event_id`.
  - **Sequence directory (`<store>/seq/`):** Per-target monotonic `op_seq` counters live in `<store>/seq/` (separate from ephemeral `.locks/`); if `seq/` is lost or a root is adopted under a new ID, `op_seq` automatically self-heals from the max `op_seq` present in `proposals/`.
  - **Compaction & cleanup:** The maintenance session runs `reflect compact-signals --actor guardian-agent` periodically to fold per-machine signal JSONL files into `summary.json` (capped at top 500 queries & 500 targets, deduplicated by `signal_id`, preserving cleared `misleading` IDs across compactions), prune event shards older than 7 days (runs even when `signals/` does not exist, locking each producer's `ev-<producer>.lockdir`), and sweep stale `.clock-*.tmp`, `.sidera-tmp-marker-*.json`, `*.releasing-*`, and `*.reclaim` leftovers in both `.locks/` and alongside `curation.yaml`.
  - **Half-done uncommitted mirrors:** If a `sidera write` revising an open proposal is killed between writing `<store>/snapshots/<id>--rev<N>.json` (empty `applied_at`) and committing SQLite, run `sidera resolve <proposal_id> --revert --actor <actor>` to drop the half-done apply and restore the exact earlier bytes (or retry the exact same `write` to complete it); for a brand-new `write` killed before commit, `discover --check-drift` flags the file as `modified`/`missing` and `pre_content_b64` in that mirror holds the original bytes.
- **Upgrading binaries across machines (`0.5.0`):** Switch all machines and running sessions to the new binary together; do not let an older binary (`< 0.5.0`) approve or revert proposals written by `0.5.0` in between (older binaries strip new frontmatter keys such as `op_seq` and `resolution_note`). Exact-byte `content_b64` proposals store their display diff in `## Payload` (`display_patch`) so older binaries refuse approval instead of writing lossy UTF-8 bytes. Policy files should declare `risk_classes` explicitly (if `risk_classes` is omitted altogether, built-in `fact_fix`, `pitfall`, and `skill` defaults still load; `delete` is never built-in). Existing pre-`0.5.0` DBs keep their indexed drift baseline intact on upgrade.

### 8. CLI Exit Codes
`0` success, `1` internal/IO error, `2` usage/validation/policy-config error (including unknown `--task` names), `3` not found, `4` policy/auth forbidden, `5` conflict (`base_sha` divergence, `patch_rev`/`patch_sha` mismatch, store marker/outage error, or lock/CAS conflict). Note: `discover --check-drift` exits `0` even when drift is found; inspect `drifted_count` and `drift[]`.

### 9. Recovery Boundary & Schema Version
- **Rebuildable from disk/config:** config-declared `knowledge_roots` (from `memory.yaml`), `knowledge_targets` + `knowledge_links` (from workspace files + `curation.yaml` via `sidera discover`), and `proposals` / `file_snapshots` (from `proposal_store` via `sidera discover --sync-proposals`).
- **SQLite-only source of truth (back up `memory.db`!):** L1 `memories` (including supersession history), runtime-registered `knowledge_roots`, `source_registry`, `recall_logs` / `recall_impressions`, `target_stats`, `target_feedback_events`, `diagnose_dismissals`, and `audit_events`. Back up `memory.db` with `sqlite3 memory.db "VACUUM INTO 'memory.backup.db';"`.
- **Schema version:** `PRAGMA user_version = 7` (strict baseline; incompatible versions are refused without modifying the DB).

### 10. Use Directly as a Go Library
```go
import (
    "context"
    "github.com/anonymous-corgi/sidera"
    "github.com/anonymous-corgi/sidera/pkg/memory"
)

cfg, _ := sidera.LoadConfig("memory.yaml")
eng, _ := sidera.Open(context.Background(), cfg)
defer eng.Close()

atlas, _ := eng.Catalog(context.Background(), memory.CatalogRequest{View: "index"})
```

---

## Documentation & Examples
- Architecture specification: [docs/rfc-001-architecture.md](docs/rfc-001-architecture.md)
- Blank-slate config: [examples/configs/blank-slate.yaml](examples/configs/blank-slate.yaml)
- Guardian config + policy: [examples/configs/guardian.yaml](examples/configs/guardian.yaml), [examples/policies/guardian-policy.yaml](examples/policies/guardian-policy.yaml)
- Workspace + n8n federated config: [examples/configs/workspace-federated.yaml](examples/configs/workspace-federated.yaml)
- Guardian / Maintenance Conversation Session SOP: [examples/prompts/maintenance-session.md](examples/prompts/maintenance-session.md)

## License
[MIT](LICENSE)
