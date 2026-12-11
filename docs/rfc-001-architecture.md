# RFC-001: Sidera — Host-Agnostic, Federated Agent Memory & Knowledge Atlas

| Field | Value |
| :--- | :--- |
| **RFC** | `001` (v0.5 Architecture) |
| **Status** | `Accepted` (Implemented through v0.5) |
| **Project / Binary** | `sidera` (`github.com/anonymous-corgi/sidera`) |
| **Target Stack** | Go · `modernc.org/sqlite` (pure Go, CGo-free) · `modelcontextprotocol/go-sdk` · stdlib `net/http` |
| **API Contract** | Go-First `pkg/memory.Engine` · 8 Orthogonal Verbs · Thin MCP / HTTP / CLI Wrappers |
| **Search** | SQLite FTS5 `unicode61` + CJK `trigram` (`enable_trigram: true` default) across Memories, Targets & Sources |
| **License** | `MIT` |
| **Date** | `2026-11-29` |

---

## 1. Executive Summary

**Sidera** (*Latin: stars / constellations*) is an open-source, single-binary **Agent Memory & Knowledge Atlas** written in Go and backed by embedded SQLite (`WAL` + `JSONB` + `FTS5`).

### Core Architectural Principles
1. **Blank-Slate Cold Start & Presaturate Litmus Test:** Zero hardcoded host paths, filenames, or workspace conventions. Day-1 bootstrap uses `Discover(mode="presaturate")` through the exact same pipeline that tracks incremental workspace growth on Day 300.
2. **Two Explicit Directory Categories:** Separates read-only `scan_roots` (`scan_only`) from writable `write_roots` (`write_target` / `read_write`) with per-root `promotion_policy` (`read_only`, `human_review`, `pr_only`, `auto`, `guardian`) enforced across all transports and optional declarative `policy_file`.
3. **Unified Atlas Indexing:** Indexes **memories** (`memories`), **host skills/rules/domains/knowledge docs** (`knowledge_targets`), and **externally-managed task tables** (`source_registry`) with FTS5 (`unicode61` + CJK `trigram`) so one `Recall` finds all relevant layers.
4. **Federated External Tables (Path B) & Explicit Recovery Boundary:** Agents, skills, and n8n own and manage their own task-specific tables. Optionally, `proposal_store` stores proposals (`proposals/<id>.md`) and pre-write snapshot mirrors (`snapshots/<id>--rev<N>.json`) on a synced volume so `knowledge_targets` and `proposals` are rebuildable from disk. Local SQLite (`memory.db`) remains the sole source of truth for L1 `memories` (plus supersession history), `source_registry`, telemetry (`recall_logs`, `target_stats`), `diagnose_dismissals`, and `audit_events`, and therefore requires periodic `VACUUM INTO` / SQLite backups. Hand-written proposal Markdown files must place section headings (`## Problem`, `## Patch`, `## Discussion`) and code fences at column 0 so unified diff context lines cannot terminate fences or switch sections.
5. **Reversible Autonomy + Background Maintenance (Decision 9, Blocklist-First):**
   - **Worker & maintenance sessions** (`promotion_policy: guardian`, `lifecycle.guardian_live_apply: true`) apply edits, adds, and `--delete`s directly on unmatched paths via `Write` with atomic per-target locking, pre-write snapshots, audit records, and one-step `revert`.
   - **Human operator** (`human_review` / `pr_only` / explicit `protected` or `human_only` policy rules, verified against configured `governance.human_actors`) approves protected changes and human-only reverts on the CLI.
   - **Continuous background Guardian maintenance session** (`examples/prompts/maintenance-session.md`) blocks on `Watch`, audits `direct_applies` and `curation_history`, reviews `pending_proposals` and `shared_signals`, and runs `compact_signals`.
6. **Go-First Core API + Thin Wrappers:** `pkg/memory.Engine` defines 8 orthogonal, privilege-aligned verbs (`Catalog`, `Recall`, `Record`, `Discover`, `Reflect`, `Write`, `Resolve`, `Watch`). MCP (7 worker / 9 maintenance tools), HTTP REST (`POST /v1/{verb}` + `/v1/revert` + `/healthz`), and CLI (including the `revert` alias) contain zero business logic.

---

## 2. System Architecture

```mermaid
flowchart TD
    subgraph Adapters["Thin Transport Wrappers (Zero Business Logic)"]
        MCP["MCP Server (Stdio - 7 Worker / 9 Maintenance Tools)"]
        HTTP["HTTP REST API (POST /v1/{verb} + /v1/revert + /healthz)"]
        CLI["Cobra CLI (incl. revert & install-base)"]
        GoLib["Embedded Go Callers (sidera.Open)"]
    end

    subgraph Contract["Public Go Engine API (8 Orthogonal Verbs)"]
        Engine["pkg/memory.Engine: Catalog | Recall | Record | Discover | Reflect | Write | Resolve | Watch"]
    end

    subgraph Core["Internal Core Engine (100% Host-Agnostic)"]
        Atlas["Atlas & Discovery (Roots + Targets + Sources + Proposal Sync)"]
        MemStore["Hybrid Memory Store (4-Way Admission + Historical Version Lookup + FTS5/Trigram)"]
        Evol["Reflect (Read-Only Diagnostics + Proposal 4-Way + Feedback)"]
        Gate["Resolve Gate (Human & Guardian Policy Enforcement + Diff + Revert)"]
    end

    subgraph Storage["Storage & Federated Layer"]
        DB["Local-Disk SQLite DB (WAL + JSONB + FTS5 + Trigram; L1 Memories SoT, Targets/Proposals Rebuildable)"]
        PropStore["Optional Markdown proposal_store (proposals/*.md + snapshots)"]
        ExtTables["External / Self-Managed Tables (Agent SQLite/CSV, n8n Data Tables - Metadata Only)"]
        ScanFS["scan_roots (Read-Only Host Discovery)"]
        WriteFS["write_roots (Policy-Gated Promotion Destinations)"]
    end

    MCP --> Engine
    HTTP --> Engine
    CLI --> Engine
    GoLib --> Engine

    Engine --> Atlas
    Engine --> MemStore
    Engine --> Evol
    Engine --> Gate

    Atlas --> DB
    Atlas --> ScanFS
    Atlas --> ExtTables
    Atlas --> PropStore
    MemStore --> DB
    Evol --> DB
    Evol --> PropStore
    Gate --> DB
    Gate --> WriteFS
    Gate --> PropStore
```

---

## 3. Data Model & SQLite Placement Safety (SQLite 3.45+)

- **Local-Disk WAL Guard, Multi-Host Shared-Write Contract & Lock Hierarchy:** SQLite WAL relies on shared memory and byte-range locks that are unsafe on network/FUSE filesystems (NFS, SMB/CIFS, FUSE, 9P, AFS, Ceph). `memory.db` must remain on local disk; on Linux, `Open()` resolves symlinks with `EvalSymlinks`, runs `statfs` on the real path, and refuses network/FUSE mounts unless `database.allow_network_fs: true` (`--allow-network-fs`) is explicitly passed. When multiple hosts share one `proposal_store` volume:
  - **Multi-host safe operations:** Read-only indexing/recall, `--dry-run` previews, `sidera write` (add, modify, and `--delete` with direct apply or proposal queuing), `sidera resolve` / `revert`, cross-machine signal appends (`<store>/signals/`), cross-machine curation history (`<store>/curation-history/`), and blocking `sidera watch` (`<store>/events/` with per-producer `(slot, byte_offset)` vector cursors, 8 rotated shards/producer, 7-day retention, and explicit `retention_gap` signaling) coordinate across hosts via per-target atomic `mkdir` locks (`<store>/.locks/<hash>.lockdir` with atomic `owner.json` lease, `.reclaim`-serialized stale takeover, background lease renewal, and filesystem-clock mtime probing immune to cross-machine wall-clock skew), `O_EXCL` pre-apply snapshot mirrors, CAS Markdown write-backs, and pre-mutation ownership + `revalidateTargetBeforeMutation` checks.
  - **Concurrency & lock hierarchy (deadlock-free):** `Write`, `Resolve`, and `Revert` do NOT hold the machine-wide local DB `.lock` while waiting for per-target locks or performing store I/O. `Write` acquires per-target `DirLock` (20s lease renewed every ~6.6s, 30s wait) and releases it before calling `reflectPropose` on queued paths; `Resolve` and `Revert` acquire per-target `DirLock` for file mutations and commit SQLite transitions with guarded CAS `WHERE` clauses; `curation.yaml` mutations serialize across DBs and hosts via `.sidera-curation.yaml.lockdir`. Writers to distinct documents run concurrently without serializing on one DB lock. Single-clock mount requirement: `.locks/` file mtimes must come from one monotonic server clock.
  - **Shared store positive proof (`.sidera-store.json`):** Initialized shared stores create `<store>/.sidera-store.json` (`store_id`) atomically via temp file + `os.Link` (never visible empty/half-written). Every reader and writer (`write` including `--dry-run`, `propose`, `resolve` including `--dry-run`, `revert` including `--dry-run`, `sync_proposals`, `watch`, `shared_signals`, and `curation.yaml`/`manifest.json` under `proposal_store.dir`) enforces one unified marker rule: malformed markers, missing markers for a previously bound DB, and mismatched `store_id`s fail closed; operators recover damaged or intentionally restored stores explicitly via `sidera discover --repair-store-marker --actor <actor>` on each DB sharing the store.
- **Write pool (`RW`)**: `MaxOpenConns(1)`, DSN pragmas: `journal_mode(WAL)`, `busy_timeout(15000)`, `foreign_keys(ON)`, `synchronous(NORMAL)`.
- **Read pool (`RO`)**: `MaxOpenConns(4)`, DSN pragmas: `mode=ro`, `query_only(ON)`, `busy_timeout(10000)`.
- **Core tables** (initialized atomically at schema `v7` in `internal/db/migrations.go`):
  1. `knowledge_roots` (`root_id`, `abs_path`, `access_mode`, `default_role`, `promotion_policy` — `guardian`, `human_review`, `pr_only`, `read_only`, `auto`, `policy_file`, `exclude_paths_json`, `role_rules_json`, `origin`, `status`)
  2. `knowledge_targets` (`target_id`, `root_id`, `rel_path`, `role`, `scope`, `title`, `summary`, `tags_json`, `content_hash`, `promotion_policy`, `status`)
  3. `source_registry` (`source_id`, `scope`, `kind`, `provider`, `location`, `description`, `when_to_use`, `field_spec_json`, `access_hint`, `meta_json`, `status`, `last_referenced_at`)
  4. `memories` (`id`, `scope`, `source_id`, `memory_type`, `title`, `summary`, `tags_json`, `entities_json`, `payload_jsonb BLOB NOT NULL` via `jsonb(?)`/`json()`, `status`, `pinned`, `confidence`, `hit_count`, `override_count`, `valid_from`, `valid_until`, `superseded_by`, `source_ref`, `last_used_at`, `expires_at`)
  5. `proposals` (`proposal_id`, `kind`, `change_kind: add|modify|delete`, `risk_class`, `scope`, `target_ref`, `target_path`, `base_sha`, `patch_rev`, `patch_sha`, `signature`, `summary`, `rationale`, `payload_json`, `evidence_ids_json` (L1 supporting memory IDs), `discussion_json`, `snapshot_id`, `status: pending|approved|rejected|applied|contested|reverted`, `resolved_at`, `resolved_by`, `resolution_note`)
  6. `file_snapshots` (`snapshot_id`, `proposal_id`, `root_id`, `rel_path`, `existed`, `pre_sha`, `post_sha`, `pre_content`, `created_at`) — mirrored atomically (`O_EXCL`) to `<proposal_store.dir>/snapshots/<proposal_id>--rev<N>.json` for file writes so one-step `revert` survives full local DB rebuilds; every `revert` also writes a pre-revert safety snapshot (`<id>--pre-revert-<snap_id>.json`). Memory-only proposal approvals (`merge_memories`, `flag_suspect`, `retire_source`) record `audit_events` instead of file snapshots.
  7. `audit_events` (`event_id`, `event_type`, `entity_type`, `entity_id`, `actor`, `before_json`, `after_json`, `created_at`)
- **Unified FTS5 Indexes**: `memories_fts`, `targets_fts`, `sources_fts` (`unicode61 remove_diacritics 2`) plus `*_fts_trigram` (`trigram`, enabled by default) and parameterized `LIKE` fallback for 1–2 rune CJK terms, with status/expiry/scope filters pushed into FTS queries before `LIMIT`.

---

## 4. The 8 Orthogonal Verbs (Privilege-Aligned Matrix)

| Layer | Read / Diagnose (Safe) | Write / Execute |
| :--- | :--- | :--- |
| **1. World Atlas (L0)** | **`Catalog`** (`l0`, `index`, `roots`, `targets`, `sources`, `proposals`, `audit`) | **`Discover`** (`register_root` with `exclude_paths`, `presaturate`, `upsert_target`, `check_drift` + `include_untracked` + `manifest_path` + `ignore_globs` + auto-skip `proposal_store`, incremental fingerprint-cached `sync_proposals`, `register_source`, `update_source`, `mark_source_dormant`, `retire_source`) |
| **2. Core Memory (L1/L2)** | **`Recall`** (unified memories + targets + sources search, L2 `ids`/`payload`, UTC-normalized historical version lookup `as_of` over `[valid_from, valid_until)`, `meta.query_ignored` for symbol-only queries) | **`Record`** (4-way `auto_check` -> `ADD / REINFORCE / SUPERSEDE / NOOP`, atomic SQL reinforce, status-guarded supersede/restore, validated `expires_at`, `override`, `pin`/`unpin`, `archive`/`restore`, atomic transactional `batch`) |
| **3. Evolution Gate** | **`Reflect`** (`diagnose` read-only worklist including `direct_applies` & `shared_signals`, `propose` 4-way proposal admission with `patch_rev`/`patch_sha`, `feedback`, `dismiss`, `compact_signals`) | **`Write`** (unified single-call add/modify with canonical unified-diff round-trip verification, policy routing to direct apply or Guardian/human proposal queue) · **`Resolve`** (`approve` / `reject` / `revert` single proposal enforcing per-root `promotion_policy`, read-only `dry_run`, `allow_protected` / `force` / `skip_sync`, deterministic lint, 3-way unified diff apply, and pre-write snapshots) · **`Watch`** (blocking cursor-based reactive event stream over `<store>/events/*.jsonl` using per-producer `(slot, byte_offset)` vector cursors with explicit `retention_gap` signaling) |

### Declarative Governance Policy (`GovernancePolicy` / `policy_file`, v0.4 Blocklist-First + Decision 9)
Loaded strictly (`KnownFields`) from YAML or Markdown YAML frontmatter (`--- ... ---`), zero hardcoded filenames in Go:
- `max_diff_lines_default` (default `200`) and `max_removed_lines_default` (optional global removed-line cap). Under **Decision 9**, size caps and deterministic content checks (secrets, PII, prompt-injection patterns) emit **`advisory_notes`** on `WriteResponse`, `direct_applies`, proposals, and `watch` events for background maintenance review — they NEVER gate `write` or `resolve`.
- `risk_classes`: per-class `max_diff_lines`, `max_added_lines`, `max_removed_lines`, `human_only`, `require_review`, `allow_actors`, `allow_declared_reasons` (`human_approved`, `high_confidence`). When multiple review-requiring rules match, `allow_actors` combines by semantic glob intersection (e.g. `team-*` + `team-alpha` allows `team-alpha`); `PolicyWarnings` in `sidera doctor` and `WriteResponse` flag unused or cancelled allow lists.
- `path_rules`: `**/`-capable globs assigning `deny: true` (hard refused), `protected: true` (human-only), `require_review: true` (Guardian review unless exempted by `allow_actors` or `allow_declared_reasons`), or a named `risk_class`. On `promotion_policy: guardian` roots with `lifecycle.guardian_live_apply: true`, unmatched paths default to direct apply (add, modify, and `write --delete`) for all sessions (including unattributed default actors flagged `unattributed: true` and maintenance sessions). Non-overridable invariants remain: control-plane files (`policy_file`, `memory.yaml`, DB, store, curation file), `exclude_paths`, and symlinks are always refused; explicit `protected`/`human_only` rules and human-applied reverts stay human-only; drift baseline acceptance stays maintenance/human-only. **Upgrade note:** Because unmatched paths are open by default and deletes are no longer built-in `human_only`, explicitly add `deny`/`require_review` rules or `risk_classes.delete: {human_only: true}` + `change_kind_floors.delete: delete` if a deployment wants gated paths or human-only deletes.
- **Unified Byte-Preservation Contract (`Write` & `Resolve`):** `GenerateUnifiedDiff` uses Myers O(ND) multi-hunk diffing over `(line, hasNL)` atoms so separate edits produce accurate line counts and deleting the final line without a trailing newline round-trips cleanly. Standard edits preserve the existing file's dominant EOL. Under Decision 9 (`#250`), line-ending quirks (new CRLF files, bare CRs, mixed CRLF/LF, or full LF↔CRLF conversions) are allowed directly with `advisory_notes` rather than refused; whenever a plain unified diff cannot reproduce the exact target bytes (including non-UTF-8 bytes, bare CRs, or EOL-changing writes), the proposal carries an exact-byte `content_b64` payload bound into `patch_sha` so both direct and reviewed apply reproduce identical bytes and `post_sha`.
- **Cross-Machine Ordering & Signal Durability:** While holding the exclusive per-target lock, every apply, delete, and revert allocates a monotonic `op_seq` (plus `prev_op_id`) in `<store>/.locks/<hash>.seq` and persists `op_seq`, `prev_op_id`, `op_id`, `resolution_note`, nanosecond `resolved_at`, `resolved_by`, `summary`, and `snapshot_id` in proposal frontmatter — giving every machine a deterministic total order immune to wall-clock skew. Zero-hit `recall` and `reflect feedback` calls buffer signals in local SQLite under a local-only buffer lock (`.sigbuf.lock`, zero store I/O) and perform a non-blocking single-flight store flush bounded to `<= 200ms`; watch events and curation history are similarly durably buffered locally and flushed on `discover --sync-proposals` (bounded to `2s`). `clear_misleading` records causal `clears_signal_ids` immune to same-second or clock-skew races. `compact_signals` locks per producer shard, deduplicates by `signal_id` (capping `summary.json` at top 500 queries & 500 targets), prunes event shards older than 7 days (under per-producer `ev-<producer>.lockdir`, even without `signals/`), and sweeps stale temp files.
- **Curation & Alias Merging:** Named worker sessions can curate targets (logged in `<store>/curation-history/` and reversible via `discover curate --restore <change_id>`) and record `verified`/`clear_misleading` feedback. Curated aliases always merge with live YAML frontmatter aliases (`--add-alias` appends without clobbering; frontmatter aliases are never copied into `curation.yaml`).
- **Policy Matrix & Revert Safety:** `Reflect(propose)` rejects file proposals targeting `scan_only` or `read_only` roots up front and validates all 14 `diagnose` task names strictly (`ErrInvalidInput` on unknown tasks). `Resolve` enforces every root's configured `promotion_policy`; workers can revert non-human applies on open or actor/reason-allowed paths (`sidera_revert` / `resolve --revert --declared-reason`), while human-applied and `protected`/`human_only` reverts stay human-only. CLI `resolve --dry-run` and `revert --dry-run` open SQLite read-only (`OpenReadOnly`).
- `lifecycle.guardian_live_apply` defaults to **`false`** so new deployments start in shadow dry-run mode safely. Set `SIDERA_REQUIRE_CONFIG=1` in automation to fail closed when no `memory.yaml` is loaded.

### Deterministic Ranking & Governance (v0.3)

- **Unified Abstraction Ladder & Host-Agnostic `role_rules`:** Per-root `role_rules: [{glob, role, volatility, knowledge_kind}]` map workspace paths (first-match-wins) onto the L4→L1 ladder (`rule`, `domain`, `skill`, `knowledge`, `memory`, `reference`) without hardcoding host directory conventions in Go. L2 `knowledge` targets carry three orthogonal attributes: `knowledge_kind` (`fact_sheet|ledger|design|note`), `volatility` (`evergreen|stateful`), and `canonical_status` (`canonical|active|draft|superseded_heuristic|superseded|archived`).
- **Rich Indexing & CJK Decomposition:** `knowledge_targets` indexes full Markdown headings (`headings_text`) and cleaned body excerpts (`body_excerpt`, up to 16K runes) alongside `aliases_json` and `enriched_summary` into weighted FTS5 (`unicode61` + `trigram`) with explicit `ORDER BY bm25(...)`. Multi-rune CJK queries split on structural particles into overlapping 3-grams (trigram FTS) and 2-grams (`LIKE` + query coverage).
- **Deterministic Version Families & Skill Grouping:** `family_key` strips directory `/vN/` segments and end-of-stem markers (`-vN`/`--vN`/`--master`/`-draft`/`-old`/`-archive`) to elect canonical heads (`master > highest vN > unversioned > draft`) and softly demote stale siblings (`superseded_heuristic`), skipping demotion when a query explicitly names the old version. Bundled skill sub-assets collapse under their parent `SKILL.md` (`matched_subassets`).
- **Clamped Log-Space Priors, Proportional BM25 & Invariants:** Positive/neutral priors (`rolePrior`, `canonicalPrior`, `authority_weight ∈ [0.5, 2.0]`, capped `log1p(inlinks)` for non-rule targets, `stateful` freshness anchored on `max(verified_at, content_changed_at)`, and config-gated `adoption_boost_weight` defaulting to `0.0`) sum in log space clamped to `[0.55, 1.85]`, and are strictly gated behind IDF-weighted `coverage >= 0.5` to prevent hub-doc bleed. BM25 scores use proportional scaling (`clamp(v/maxV, 0.05, 1.0)`) so irrelevant low-score candidates cannot perturb top hits, a post-scoring invariant ensures superseded docs never outrank their live successor, explicitly superseded targets are hidden by default unless `include_superseded=true` or explicitly queried (relative path, exact bounded filename with extension, or explicit non-master version marker), and skill sub-asset lifting enforces parent status/archived/superseded/scope filters and applies the parent's own demotion multiplier. `RecallRequest.Explain` exposes the complete `ScoreBreakdown` (including memory `confidence`/`hit_factor`/`status_mult`/`pin_mult` and target `subasset_lift`/`superseded_capped`).
- **Durable Curation Overlay (`curation.yaml`):** Target curation (`role`, `scope`, `title`, `summary`, `tags`, `aliases`, `enriched_summary`, `knowledge_kind`, `volatility`, `canonical_status`, `superseded_by`, `authority_weight`, `verified_at`, `enriched_hash`), `knowledge_links` (extracted in linear `O(N)` time with strict filename boundaries), and `target_stats` are keyed by natural key `root_id:rel_path` (with deterministic `target_id`). When `curation.file` is unset, Sidera keeps using `<config_dir>/curation.yaml` if one already exists and otherwise defaults to `<db_dir>/curation.yaml` (shared `memory.yaml` setups should set `curation.file` explicitly; relative paths resolve against `memory.yaml`'s directory). The overlay supports explicit `--clear-*`, `remove_curation`, and `rename_curation` without `lstat` on deleted files, validates enum values with `invalid_overlay_value`/`invalid_overlay_yaml` anomaly reporting, and self-excludes Sidera control-plane files from indexing.
- **Schema v7 Initialization & Concurrency Safety (`PRAGMA user_version = 7`):** Read-only opens on an already-initialized WAL+trigram v7 DB perform zero write transactions. Fresh schema initialization (and optional trigram setup on an existing v7 DB) coordinates through `.migrate.lock` and a single `BEGIN IMMEDIATE` transaction on a pinned connection. Databases with `user_version > 7` or older incompatible schemas (`user_version` 1–6, or `0` with existing tables) are refused cleanly before taking locks or modifying the file; schema `7` is treated as the baseline schema with no in-place legacy upgrades or automatic pre-upgrade backups.
- **Relative Config Paths & Safe Crawls:** All relative paths declared in `memory.yaml` resolve against `memory.yaml`'s directory; `doctor` prints resolved `database`/`curation_file`/`proposal_store` paths and validates every active root's `policy_file`; missing `curation.yaml` auto-exports all curated SQLite columns instead of wiping them (without creating a missing parent directory for an explicit `curation.file`); `presaturate` counts oversized/unreadable/deeper files as seen, always marks newly `exclude_paths`-matched rows missing while guarding remaining missing rows against empty/unmounted mounts, keeps `memory.yaml` and `policy_file` visible to crawl/recall/drift while enforcing the write wall, and binds snapshot mirror reconciliation to `patch_sha`.
- **Search Telemetry, Feedback & Strictly Read-Only `Diagnose`:** Recall telemetry and `source_registry.last_referenced_at` touches run in a single short 200ms transaction (dropped silently on write contention; skipped on `SkipTelemetry`, `guardian*`, `eval*`, or read-only handles). `Reflect(mode="feedback")` deduplicates per `(target_key, actor, signal, day_utc)` via `target_feedback_events`, auto-clears `misleading` when target `content_hash` changes, applies 90-day exponential decay, and allows any named actor to record `adopted`, `misleading`, `verified` (logged in `curation_history`), and `clear_misleading` (causal ID clearing). `Reflect(mode="diagnose")` is 100% read-only (retention pruning runs during `presaturate` / `prune_telemetry`), isolates per-section errors into `meta.section_errors`, clears `zero_hit_queries` once a later run hits, caps `stale_memories`/`unenriched_targets` with exact `*_total`/`*_truncated` metadata, and supports `Reflect(mode="dismiss")` (`diagnose_dismissals`) and atomic multi-supersede (`supersede_ids`).
- **Guardian Governance (`promotion_policy: guardian`):** Inverted actor defaults (`governance.human_actors`): ONLY configured human actors count as human; every other identity (including `guardian*`, workers, `cli`, `mcp`, `http`) is subject to guardian policy gates. Under Decision 9 (blocklist-first), unmatched paths are open for direct apply (including `--delete`); explicit `policy_file` rules declare `deny`, `protected`/`human_only`, or `require_review` gates. Queued approvals on guardian roots require exact `--rev` and `--patch-sha` pinning (invalidated on body edit), enforce anti-self-approval across all authors/revisers (`created_by`, `revised_by`, `authors_json`) and refuse unattributed/adapter-default authors, require exact `base_sha` match unless `--allow-fuzzy` is passed, hard-block explicit Tier-2 `protected`/`human_only` rules for non-humans, gate `revert` through full policy/Tier-2/live-apply checks with pre-mutation revalidation, key snapshot mirrors by `(proposal_id, patch_rev)` with crash reconciliation, and surface/auto-repair lagging Markdown write-backs (`unsynced_writebacks` / `sync_proposals`). **Residual risk:** CLI `--actor` is self-declared (any shell-capable local process can pass any `--actor` string), so per-root policy files, `exclude_paths`, self-governance walls, and pre-write snapshots remain the primary enforcement boundary.

---

## 5. Security & Transport Parity

- **Path Confinement & Root Boundaries:** `confinedPath` resolves symlinks via `filepath.EvalSymlinks`; guardian roots reject any symlink component along lexical paths; overlapping writable roots are rejected on registration (`checkMostSpecificRoot` enforces inner-root ownership); config-origin roots removed from `memory.yaml` are automatically marked `disabled`; `isPathExcluded` tests every ancestor directory prefix.
- **Read-Only vs Write-Target Separation:** `Resolve` strictly refuses writes or reverts inside any `scan_only` or `disabled` root.
- **Deterministic Patch Linter:** Detects secrets (AWS, GitHub, OpenAI, Google, Slack, PEM private keys), PII (US SSN, Luhn payment cards), prompt-injection markers / BiDi overrides, and diffs exceeding configured line caps, emitting `advisory_notes` for background maintenance review.
- **HTTP Network & Credential-Bound Privilege Separation:** `GET /healthz` + `POST /v1/{catalog|recall|record|write|revert|watch|discover|reflect|resolve}`; loopback default (`127.0.0.1:8765`), mandatory Bearer token for non-loopback binds, credential-bound `Principal` mapping (`WorkerActor`, `AdminActor`, per-token `Principals` map, and `SIDERA_ADMIN_TOKEN` / `SIDERA_HTTP_WORKER_ACTOR` / `SIDERA_HTTP_ADMIN_ACTOR`): on `/v1/write`, `/v1/revert`, and credential-bound `/v1/resolve`, caller actor identity derives strictly from the authenticated credential (preventing actor spoofing; without `--worker-actor`, `/v1/write` and `/v1/revert` run as `"http"` and refuse any other actor with 403; with one token + `--worker-actor`, `/v1/resolve` is also bound to that worker actor so admin approvals require `SIDERA_ADMIN_TOKEN`). `reason: "human_approved"` matches CLI/MCP behavior. Worker tokens can call `/v1/revert` on non-human open/allowed paths, and are blocked from `/v1/resolve` (when `SIDERA_ADMIN_TOKEN` is set), maintenance-only `/v1/discover` & `/v1/reflect` mutations (`register_root`/`retire_root`/`mark_missing`/`repair_store_marker`/`promotion_policy`, `dismiss`, `compact_signals`), and impersonating `governance.human_actors`; strict JSON (`DisallowUnknownFields`) and typed sentinel HTTP status mapping (`400`, `403`, `404`, `409`, `500`, `504`).
- **MCP Safe-by-Default Privilege Separation:** `sidera mcp` defaults to **7 worker tools** (`sidera_catalog`, `sidera_recall`, `sidera_record`, `sidera_discover`, `sidera_reflect`, `sidera_write`, `sidera_revert`, with `sidera_write` strictly bound to the server session actor; omits `sidera_resolve` and `sidera_watch`, blocks maintenance-only root/baseline/store mutations on `sidera_discover`, and blocks `dismiss`/`compact_signals` on `sidera_reflect`). Pass `--enable-resolve` explicitly only for trusted Guardian/maintenance MCP sessions (exposing all **9 tools**); default MCP actor is always `"mcp"`, and per-call `governance.human_actors` identities are refused across all MCP tools.
- **CLI Semantic Exit Codes:** `0` OK, `1` internal/IO, `2` usage/validation (`ErrInvalidInput`), `3` not found (`ErrNotFound`), `4` forbidden (`ErrForbidden`), `5` retryable conflict (`ErrConflict` / `ErrNeedsRebase`).

---

## 6. Roadmap

| Phase | Scope | Status |
| :--- | :--- | :--- |
| **v0.1 — Core MVP** | Public `pkg/memory.Engine` (6 verbs), SQLite WAL/JSONB/FTS5+trigram across memories+targets+sources, `scan_roots` vs `write_roots`, blank-slate `presaturate`, Path B `source_registry`, thin Stdio MCP + HTTP REST + CLI | **Implemented** |
| **v0.2 — Markdown SoT, Unified Diff & Rollback** | Declarative `policy_file` (YAML/Markdown frontmatter), proposal 4-way admission (`patch_rev`), pure-Go unified diff (3-way offset + lint), pre-write snapshots + `revert`, `untracked` drift + `manifest.json`, rebuildable Markdown `proposal_store` (`sync_proposals`), Linux `statfs` local-disk guard | **Implemented** |
| **v0.3 — Google-Style Ranking, Telemetry & Guardian Loop** | Schema v4 (`user_version=4`), per-root `role_rules`, full headings/body weighted BM25 + CJK n-gram decomposition + coverage, clamped log-space priors + relevance gating + `explain`, deterministic version families, skill sub-asset grouping, durable natural-key `curation.yaml` overlay, `recall_logs` + deduped impressions + `Reflect(feedback)`, `promotion_policy: guardian` with hard Tier-2 & anti-self-approval guards | **Implemented** |
| **v0.4 — Distribution & Optional Semantic Boost** | Streamable HTTP `/mcp`, n8n workflow templates, optional local embeddings (`sqlite-vec` / ONNX / Ollama) via `Recall.Options`, GoReleaser binaries | Planned |
