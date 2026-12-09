# RFC-001: Sidera — Host-Agnostic, Federated Agent Memory & Knowledge Atlas

| Field | Value |
| :--- | :--- |
| **RFC** | `001` (v0.2 Spec) |
| **Status** | `Accepted` (Implemented in v0.2) |
| **Project / Binary** | `sidera` (`github.com/anonymous-corgi/sidera`) |
| **Target Stack** | Go · `modernc.org/sqlite` (pure Go, CGo-free) · `modelcontextprotocol/go-sdk` · stdlib `net/http` |
| **API Contract** | Go-First `pkg/memory.Engine` · 6 Orthogonal Verbs · Thin MCP / HTTP / CLI Wrappers |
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
5. **Two Governance Modes for `Resolve`:**
   - **Human operator** (`human_review` / `pr_only` / Tier 2 `protected` paths and deletes, verified against configured `governance.human_actors`)
   - **Guardian background agent session** (`promotion_policy: guardian`, `examples/prompts/maintenance-session.md`) authorized to review diagnostics and resolve Tier 1 proposals within declarative default-deny policy bounds, with unified diff apply, deterministic lint, pre-write snapshots, and one-step `revert`
6. **Go-First Core API + Thin Wrappers:** `pkg/memory.Engine` defines 6 orthogonal, privilege-aligned verbs (`Catalog`, `Recall`, `Record`, `Discover`, `Reflect`, `Resolve`). MCP, HTTP REST (`POST /v1/{verb}`), and CLI (including the `revert` alias) contain zero business logic.

---

## 2. System Architecture

```mermaid
flowchart TD
    subgraph Adapters["Thin Transport Wrappers (Zero Business Logic)"]
        MCP["MCP Server (Stdio - 6 Tools)"]
        HTTP["HTTP REST API (POST /v1/{verb} + /healthz)"]
        CLI["Cobra CLI (incl. revert)"]
        GoLib["Embedded Go Callers (sidera.Open)"]
    end

    subgraph Contract["Public Go Engine API (6 Orthogonal Verbs)"]
        Engine["pkg/memory.Engine: Catalog | Recall | Record | Discover | Reflect | Resolve"]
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
  - **Multi-host safe operations:** Read-only indexing/recall, `--dry-run` previews, `sidera write` (direct apply & proposal queuing), `sidera resolve` / `revert`, cross-machine signal appends (`<store>/signals/`), and blocking `sidera watch` (`<store>/events/` with per-producer `(slot, byte_offset)` vector cursors) coordinate across hosts via per-target atomic `mkdir` locks (`<store>/.locks/<hash>.lockdir` with `owner.json` lease + stale recovery), `O_EXCL` pre-apply snapshot mirrors, CAS Markdown write-backs, and a shared pre-mutation revalidation gate (`revalidateTargetBeforeMutation`) checking symlink confinement, root exclusions, existence, and `pre_sha` immediately before disk writes across both direct and reviewed apply.
  - **Global lock hierarchy (deadlock-free):** Every local mutating verb acquires locks strictly in `Level 1 (local DB .lock) -> Level 2 (cross-machine target .lockdir) -> Level 3 (leaf shard .lockdir)` order, never re-entering Level 1.
  - **Shared store positive proof:** Initialized shared stores maintain `<store>/.sidera-store.json` (`store_id`). Outage checks and `flushPendingRootAdoptions` require positive proof that the expected store is mounted and readable (never acknowledging a root transition against an empty mountpoint even on a host with zero locally cached proposals).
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

### Declarative Governance Policy (`GovernancePolicy` / `policy_file`, v0.4 Blocklist-First)
Loaded strictly (`KnownFields`) from YAML or Markdown YAML frontmatter (`--- ... ---`), zero hardcoded filenames in Go:
- `max_diff_lines_default` (default `200`) and `max_removed_lines_default` (optional global removed-line cap).
- `risk_classes`: per-class `max_diff_lines`, `max_added_lines`, `max_removed_lines`, `human_only`, `require_review`, `allow_actors`, `allow_declared_reasons` (`human_approved`, `high_confidence`). Component-wise strictest merge takes the minimum over explicit positive limits and unions/intersects restrictions conservatively (strictest matching rule wins).
- `path_rules`: `**/`-capable globs assigning `deny: true` (hard refused), `protected: true` (human-only), `require_review: true` (Guardian review unless exempted by `allow_actors` or `allow_declared_reasons`), or a named `risk_class`. On `promotion_policy: guardian` roots, v0.4 operates in **simplified blocklist-first mode**: unmatched paths under a writable root default to direct apply within `max_diff_lines_default` / `max_removed_lines_default` caps and passing lint; operators declare only exceptions (`deny`, `protected`, `require_review`). Hardcoded invariants remain non-overridable: control-plane files (`policy_file`, `memory.yaml`, DB, store, curation file), `exclude_paths`, and symlinks are always refused; deletes are always human-only; over-cap or lint-failing edits fall back to Guardian review. **Upgrade note:** Because v0.4 changes unmatched paths from legacy v0.3 default-deny to blocklist-first and uses strict `KnownFields(true)` YAML decoding, upgrade binaries before adding v0.4 policy keys and explicitly add `deny: true` or `require_review: true` rules for any paths that must remain gated.
- **Unified Byte-Preservation Contract (`Write` & `Resolve`):** New files use LF (`\n`); edits to existing files preserve the file's dominant EOL (`LF` or `CRLF`) and untouched context EOLs, and support trailing-newline-only edits. `Write` verifies lossless round-trip through `FormatUnifiedDiff` + `ApplyUnifiedDiff` before applying or queuing so direct and reviewed writes always produce identical bytes and `post_sha`.
- `change_kind_floors`: maps `add` / `modify` / `delete` (case-insensitive) to a minimum floor `risk_class` derived from the parsed unified diff (`+++ /dev/null` -> `delete`, `--- /dev/null` -> `add`); if a `delete` risk class exists and `change_kind_floors.delete` is omitted, an implicit `delete` floor applies automatically. Hunkless deletes count actual target file lines against `max_removed_lines` and `max_diff_lines`.
- **Policy Matrix & Revert Safety:** `Reflect(propose)` rejects file proposals targeting `scan_only` or `read_only` roots up front. `Resolve` enforces every root's configured `promotion_policy` (`read_only` refuses all approvals/writes/reverts; `pr_only` allows human approval without `--apply-write` and human `reject`, marks open proposals `awaiting_human: true`, and refuses filesystem writes/reverts; `human_review` requires configured `governance.human_actors`; `guardian` applies Tier 1 policy-bounded rules with inverted actor defaults; `auto` requires an explicit non-default actor). CLI `resolve --dry-run` and `revert --dry-run` open SQLite read-only (`OpenReadOnly` — zero DB creation, zero migrations, zero `syncConfigSeeds`, zero logical DB/audit/Markdown/Sidera-lock writes, failing closed on unsynchronized `memory.yaml` until `sidera doctor` runs; note that because WAL mode opens without `immutable=1`, SQLite itself may still create transient empty `-wal`/`-shm` coordination sidecars in the DB directory). `revert` selects snapshots via one shared `selectRevertSnapshot` helper across dry-run and live paths (invalidating stale cached snapshot IDs across revisions/destinations), requires `status == "applied"` and current SHA == `post_sha` unless `force: true` (`--force`) is passed (human-only on `guardian` and `human_review` roots; explicit non-default actor on `auto` roots), and always captures a pre-revert safety snapshot.
- `lifecycle.guardian_live_apply` defaults to **`false`** so new deployments start in shadow dry-run mode safely. Set `SIDERA_REQUIRE_CONFIG=1` in automation to fail closed when no `memory.yaml` is loaded.

### Deterministic Ranking & Governance (v0.3)

- **Unified Abstraction Ladder & Host-Agnostic `role_rules`:** Per-root `role_rules: [{glob, role, volatility, knowledge_kind}]` map workspace paths (first-match-wins) onto the L4→L1 ladder (`rule`, `domain`, `skill`, `knowledge`, `memory`, `reference`) without hardcoding host directory conventions in Go. L2 `knowledge` targets carry three orthogonal attributes: `knowledge_kind` (`fact_sheet|ledger|design|note`), `volatility` (`evergreen|stateful`), and `canonical_status` (`canonical|active|draft|superseded_heuristic|superseded|archived`).
- **Rich Indexing & CJK Decomposition:** `knowledge_targets` indexes full Markdown headings (`headings_text`) and cleaned body excerpts (`body_excerpt`, up to 16K runes) alongside `aliases_json` and `enriched_summary` into weighted FTS5 (`unicode61` + `trigram`) with explicit `ORDER BY bm25(...)`. Multi-rune CJK queries split on structural particles into overlapping 3-grams (trigram FTS) and 2-grams (`LIKE` + query coverage).
- **Deterministic Version Families & Skill Grouping:** `family_key` strips directory `/vN/` segments and end-of-stem markers (`-vN`/`--vN`/`--master`/`-draft`/`-old`/`-archive`) to elect canonical heads (`master > highest vN > unversioned > draft`) and softly demote stale siblings (`superseded_heuristic`), skipping demotion when a query explicitly names the old version. Bundled skill sub-assets collapse under their parent `SKILL.md` (`matched_subassets`).
- **Clamped Log-Space Priors, Proportional BM25 & Invariants:** Positive/neutral priors (`rolePrior`, `canonicalPrior`, `authority_weight ∈ [0.5, 2.0]`, capped `log1p(inlinks)` for non-rule targets, `stateful` freshness anchored on `max(verified_at, content_changed_at)`, and config-gated `adoption_boost_weight` defaulting to `0.0`) sum in log space clamped to `[0.55, 1.85]`, and are strictly gated behind IDF-weighted `coverage >= 0.5` to prevent hub-doc bleed. BM25 scores use proportional scaling (`clamp(v/maxV, 0.05, 1.0)`) so irrelevant low-score candidates cannot perturb top hits, a post-scoring invariant ensures superseded docs never outrank their live successor, explicitly superseded targets are hidden by default unless `include_superseded=true` or explicitly queried (relative path, exact bounded filename with extension, or explicit non-master version marker), and skill sub-asset lifting enforces parent status/archived/superseded/scope filters and applies the parent's own demotion multiplier. `RecallRequest.Explain` exposes the complete `ScoreBreakdown` (including memory `confidence`/`hit_factor`/`status_mult`/`pin_mult` and target `subasset_lift`/`superseded_capped`).
- **Durable Curation Overlay (`curation.yaml`):** Target curation (`role`, `scope`, `title`, `summary`, `tags`, `aliases`, `enriched_summary`, `knowledge_kind`, `volatility`, `canonical_status`, `superseded_by`, `authority_weight`, `verified_at`, `enriched_hash`), `knowledge_links` (extracted in linear `O(N)` time with strict filename boundaries), and `target_stats` are keyed by natural key `root_id:rel_path` (with deterministic `target_id`). When `curation.file` is unset, Sidera keeps using `<config_dir>/curation.yaml` if one already exists and otherwise defaults to `<db_dir>/curation.yaml` (shared `memory.yaml` setups should set `curation.file` explicitly; relative paths resolve against `memory.yaml`'s directory). The overlay supports explicit `--clear-*`, `remove_curation`, and `rename_curation` without `lstat` on deleted files, validates enum values with `invalid_overlay_value`/`invalid_overlay_yaml` anomaly reporting, and self-excludes Sidera control-plane files from indexing.
- **Schema v7 Initialization & Concurrency Safety (`PRAGMA user_version = 7`):** Read-only opens on an already-initialized WAL+trigram v7 DB perform zero write transactions. Fresh schema initialization (and optional trigram setup on an existing v7 DB) coordinates through `.migrate.lock` and a single `BEGIN IMMEDIATE` transaction on a pinned connection. Databases with `user_version > 7` or older incompatible schemas (`user_version` 1–6, or `0` with existing tables) are refused cleanly before taking locks or modifying the file; schema `7` is treated as the baseline schema with no in-place legacy upgrades or automatic pre-upgrade backups.
- **Relative Config Paths & Safe Crawls:** All relative paths declared in `memory.yaml` resolve against `memory.yaml`'s directory; `doctor` prints resolved `database`/`curation_file`/`proposal_store` paths and validates every active root's `policy_file`; missing `curation.yaml` auto-exports all curated SQLite columns instead of wiping them (without creating a missing parent directory for an explicit `curation.file`); `presaturate` counts oversized/unreadable/deeper files as seen, always marks newly `exclude_paths`-matched rows missing while guarding remaining missing rows against empty/unmounted mounts, keeps `memory.yaml` and `policy_file` visible to crawl/recall/drift while enforcing the write wall, and binds snapshot mirror reconciliation to `patch_sha`.
- **Search Telemetry, Feedback & Strictly Read-Only `Diagnose`:** Recall telemetry and `source_registry.last_referenced_at` touches run in a single short 200ms transaction (dropped silently on write contention; skipped on `SkipTelemetry`, `guardian*`, or `eval*`). `Reflect(mode="feedback")` deduplicates per `(target_key, actor, signal, day_utc)` via `target_feedback_events`, auto-clears `misleading` when target `content_hash` changes, applies 90-day exponential decay, and restricts `verified` / `clear_misleading` to curation-authorized actors. `Reflect(mode="diagnose")` is 100% read-only (retention pruning runs during `presaturate` / `prune_telemetry`), isolates per-section errors into `meta.section_errors`, clears `zero_hit_queries` once a later run hits, caps `stale_memories`/`unenriched_targets` with exact `*_total`/`*_truncated` metadata, and supports `Reflect(mode="dismiss")` (`diagnose_dismissals`) and atomic multi-supersede (`supersede_ids`).
- **Guardian Governance (`promotion_policy: guardian`):** Inverted actor defaults (`governance.human_actors`): ONLY configured human actors count as human; every other identity (including `guardian*`, workers, `cli`, `mcp`, `http`) is subject to guardian policy gates. Approvals on guardian roots require exact `--rev` and `--patch-sha` pinning (invalidated on body edit), enforce anti-self-approval across all authors/revisers (`created_by`, `revised_by`, `authors_json`) and refuse unattributed/adapter-default authors, require exact `base_sha` match unless `--allow-fuzzy` is passed, hard-block Tier-2 `protected`/`human_only` paths and ALL `delete` changes for non-humans, gate `revert` through full policy/Tier-2/live-apply checks, key snapshot mirrors by `(proposal_id, patch_rev)` with crash reconciliation, and surface/auto-repair lagging Markdown write-backs (`unsynced_writebacks` / `sync_proposals`). **Residual risk:** CLI `--actor` is self-declared (any shell-capable local process can pass any `--actor` string), so per-root default-deny policy files, `exclude_paths`, self-governance walls, and pre-write snapshots remain the primary enforcement boundary.

---

## 5. Security & Transport Parity

- **Path Confinement & Root Boundaries:** `confinedPath` resolves symlinks via `filepath.EvalSymlinks`; guardian roots reject any symlink component along lexical paths; overlapping writable roots are rejected on registration (`checkMostSpecificRoot` enforces inner-root ownership); config-origin roots removed from `memory.yaml` are automatically marked `disabled`; `isPathExcluded` tests every ancestor directory prefix.
- **Read-Only vs Write-Target Separation:** `Resolve` strictly refuses writes or reverts inside any `scan_only` or `disabled` root.
- **Deterministic Patch Linter:** Rejects secrets (AWS, GitHub, OpenAI, Google, Slack, PEM private keys), PII (US SSN, Luhn payment cards), prompt-injection markers / BiDi overrides, and diffs exceeding `max_diff_lines`.
- **HTTP Network & Credential-Bound Privilege Separation:** `GET /healthz` + `POST /v1/{catalog|recall|record|write|watch|discover|reflect|resolve}`; loopback default (`127.0.0.1:8765`), mandatory Bearer token for non-loopback binds, credential-bound `Principal` mapping (`WorkerActor`, `AdminActor`, per-token `Principals` map, and `SIDERA_ADMIN_TOKEN` / `SIDERA_HTTP_WORKER_ACTOR` / `SIDERA_HTTP_ADMIN_ACTOR`): on `/v1/write` (and credential-bound `/v1/resolve`), caller actor identity and `allow_actors` / `human_approved` write privileges derive strictly from the authenticated credential (never untrusted JSON `actor` strings; `reason: "human_approved"` requires a separately authenticated human credential), worker tokens are blocked from `/v1/resolve`, privileged `/v1/discover` & `/v1/reflect` mutations, and impersonating `governance.human_actors`; strict JSON (`DisallowUnknownFields`) and typed sentinel HTTP status mapping (`400`, `403`, `404`, `409`, `500`, `504`).
- **MCP Safe-by-Default Privilege Separation:** `sidera mcp` defaults to **6 worker tools** (`sidera_catalog`, `sidera_recall`, `sidera_record`, `sidera_discover`, `sidera_reflect`, `sidera_write`, with `sidera_write` strictly bound to the server session actor; omits `sidera_resolve` and `sidera_watch`, blocks privileged curation/root mutations on `sidera_discover`, and blocks `dismiss`/`verified`/`clear_misleading` mutations on `sidera_reflect`). Pass `--enable-resolve` explicitly only for trusted Guardian/maintenance MCP sessions (exposing all **8 tools**); default MCP actor is always `"mcp"` (never privileged), and per-call `governance.human_actors` identities are refused across all MCP tools.
- **CLI Semantic Exit Codes:** `0` OK, `1` internal/IO, `2` usage/validation (`ErrInvalidInput`), `3` not found (`ErrNotFound`), `4` forbidden (`ErrForbidden`), `5` retryable conflict (`ErrConflict` / `ErrNeedsRebase`).

---

## 6. Roadmap

| Phase | Scope | Status |
| :--- | :--- | :--- |
| **v0.1 — Core MVP** | Public `pkg/memory.Engine` (6 verbs), SQLite WAL/JSONB/FTS5+trigram across memories+targets+sources, `scan_roots` vs `write_roots`, blank-slate `presaturate`, Path B `source_registry`, thin Stdio MCP + HTTP REST + CLI | **Implemented** |
| **v0.2 — Markdown SoT, Unified Diff & Rollback** | Declarative `policy_file` (YAML/Markdown frontmatter), proposal 4-way admission (`patch_rev`), pure-Go unified diff (3-way offset + lint), pre-write snapshots + `revert`, `untracked` drift + `manifest.json`, rebuildable Markdown `proposal_store` (`sync_proposals`), Linux `statfs` local-disk guard | **Implemented** |
| **v0.3 — Google-Style Ranking, Telemetry & Guardian Loop** | Schema v4 (`user_version=4`), per-root `role_rules`, full headings/body weighted BM25 + CJK n-gram decomposition + coverage, clamped log-space priors + relevance gating + `explain`, deterministic version families, skill sub-asset grouping, durable natural-key `curation.yaml` overlay, `recall_logs` + deduped impressions + `Reflect(feedback)`, `promotion_policy: guardian` with hard Tier-2 & anti-self-approval guards | **Implemented** |
| **v0.4 — Distribution & Optional Semantic Boost** | Streamable HTTP `/mcp`, n8n workflow templates, optional local embeddings (`sqlite-vec` / ONNX / Ollama) via `Recall.Options`, GoReleaser binaries | Planned |
