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
2. **Two Explicit Directory Categories:** Separates read-only `scan_roots` (`scan_only`) from writable `write_roots` (`write_target` / `read_write`) with per-root `promotion_policy` (`read_only`, `human_review`, `pr_only`, `auto`, `quorum`) and optional declarative `policy_file`.
3. **Unified Atlas Indexing:** Indexes **memories** (`memories`), **host skills/rules/domains/knowledge docs** (`knowledge_targets`), and **externally-managed task tables** (`source_registry`) with FTS5 (`unicode61` + CJK `trigram`) so one `Recall` finds all relevant layers.
4. **Federated External Tables (Path B) & Optional Markdown SoT:** Agents, skills, and n8n own and manage their own task-specific tables. Optionally, `proposal_store` stores proposals (`proposals/<id>.md`), immutable per-session evidence files (`evidence/<id>/<root_conv_id>--<task_id>--rev<N>--<kind>.md`), and pre-write snapshot mirrors (`snapshots/<id>.json`) on a synced volume while local SQLite acts as a **local-disk, rebuildable index**. Hand-written proposal Markdown files must place section headings (`## Problem`, `## Patch`, `## Discussion`) and code fences at column 0 so unified diff context lines cannot terminate fences or switch sections.
5. **Three Governance Modes for `Resolve`:**
   - **Human operator** (`human_review` / `pr_only` / `protected` paths)
   - **Guardian background agent session** (`examples/prompts/maintenance-session.md`) authorized to review diagnostics and resolve proposals within configured policy bounds
   - **Deterministic `quorum` settlement** (`Resolve(mode="settle_quorum", dry_run)`) evaluating independent typed evidence, unified diff 3-way apply, lint, cooldowns, and surfacing `contested` proposals + next-step hints (`needs_scope_merge`, `needs_judge`, `needs_ab_test`, `needs_rebase`) for an external curator/judge session
6. **Go-First Core API + Thin Wrappers:** `pkg/memory.Engine` defines 6 orthogonal, privilege-aligned verbs (`Catalog`, `Recall`, `Record`, `Discover`, `Reflect`, `Resolve`). MCP, HTTP REST (`POST /v1/{verb}`), and CLI (including aliases `curator run` and `revert`) contain zero business logic.

---

## 2. System Architecture

```mermaid
flowchart TD
    subgraph Adapters["Thin Transport Wrappers (Zero Business Logic)"]
        MCP["MCP Server (Stdio - 6 Tools)"]
        HTTP["HTTP REST API (POST /v1/{verb} + /healthz)"]
        CLI["Cobra CLI (incl. curator run & revert)"]
        GoLib["Embedded Go Callers (sidera.Open)"]
    end

    subgraph Contract["Public Go Engine API (6 Orthogonal Verbs)"]
        Engine["pkg/memory.Engine: Catalog | Recall | Record | Discover | Reflect | Resolve"]
    end

    subgraph Core["Internal Core Engine (100% Host-Agnostic)"]
        Atlas["Atlas & Discovery (Roots + Targets + Sources + Proposal Sync)"]
        MemStore["Hybrid Memory Store (4-Way Admission + Bi-Temporal + FTS5/Trigram)"]
        Evol["Reflect (Read-Only Diagnostics + Proposal 4-Way + Typed Evidence)"]
        Gate["Resolve Gate (Human / Guardian / Deterministic Quorum + Diff + Revert)"]
    end

    subgraph Storage["Storage & Federated Layer"]
        DB["Local-Disk SQLite DB (WAL + JSONB + FTS5 + Trigram, Rebuildable)"]
        PropStore["Optional Markdown proposal_store (proposals/*.md + evidence/*/*.md + snapshots)"]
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

- **Local-Disk WAL Guard:** SQLite WAL relies on shared memory and byte-range locks that are unsafe on network/FUSE filesystems (NFS, SMB/CIFS, FUSE, 9P, AFS, Ceph). `memory.db` must remain on local disk; on Linux, `Open()` runs `statfs` and refuses network/FUSE mounts unless `database.allow_network_fs: true` (`--allow-network-fs`) is explicitly passed.
- **Write pool (`RW`)**: `MaxOpenConns(1)`, DSN pragmas: `journal_mode(WAL)`, `busy_timeout(5000)`, `foreign_keys(ON)`, `synchronous(NORMAL)`.
- **Read pool (`RO`)**: `MaxOpenConns(4)`, DSN pragmas: `mode=ro`, `query_only(ON)`, `busy_timeout(3000)`.
- **Core tables** (with transparent v0.1 -> v0.2 migration in `internal/db/migrations.go`):
  1. `knowledge_roots` (`root_id`, `abs_path`, `access_mode`, `default_role`, `promotion_policy` incl. `quorum`, `policy_file`, `origin`, `status`)
  2. `knowledge_targets` (`target_id`, `root_id`, `rel_path`, `role`, `scope`, `title`, `summary`, `tags_json`, `content_hash`, `promotion_policy`, `status`)
  3. `source_registry` (`source_id`, `scope`, `kind`, `provider`, `location`, `description`, `when_to_use`, `field_spec_json`, `access_hint`, `meta_json`, `status`, `last_referenced_at`)
  4. `memories` (`id`, `scope`, `source_id`, `memory_type`, `title`, `summary`, `tags_json`, `entities_json`, `payload_jsonb BLOB NOT NULL` via `jsonb(?)`/`json()`, `status`, `pinned`, `confidence`, `hit_count`, `override_count`, `valid_from`, `valid_until`, `superseded_by`, `source_ref`, `last_used_at`, `expires_at`)
  5. `proposals` (`proposal_id`, `kind`, `change_kind: add|modify|delete`, `risk_class`, `scope`, `target_ref`, `target_path`, `base_sha`, `patch_rev`, `signature`, `summary`, `rationale`, `payload_json`, `evidence_ids_json`, `discussion_json`, `snapshot_id`, `status: pending|approved|rejected|applied|contested|reverted`, `last_evidence_at`, `resolved_at`, `resolved_by`, `resolution_note`)
  6. `proposal_evidence` (`evidence_id`, `proposal_id`, `kind: hit|verified|failed|objection`, `patch_rev`, `root_conv_id`, `task_id`, `task_type`, `identity`, `objection_type: wrong|narrower|conflicts|outdated`, `note`, `source_file`, `created_at`, `UNIQUE(proposal_id, root_conv_id, task_id, kind)`)
  7. `file_snapshots` (`snapshot_id`, `proposal_id`, `root_id`, `rel_path`, `existed`, `pre_sha`, `post_sha`, `pre_content`, `created_at`) — also mirrored to `<proposal_store.dir>/snapshots/<proposal_id>.json` so one-step `revert` survives full local DB rebuilds.
  8. `audit_events` (`event_id`, `event_type`, `entity_type`, `entity_id`, `actor`, `before_json`, `after_json`, `created_at`)
- **Unified FTS5 Indexes**: `memories_fts`, `targets_fts`, `sources_fts` (`unicode61 remove_diacritics 2`) plus `*_fts_trigram` (`trigram`, enabled by default) and parameterized `LIKE` fallback for 1–2 rune CJK terms.

---

## 4. The 6 Orthogonal Verbs (Privilege-Aligned Matrix)

| Layer | Read / Diagnose (Safe) | Write / Execute |
| :--- | :--- | :--- |
| **1. World Atlas (L0)** | **`Catalog`** (`l0`, `roots`, `targets`, `sources`, `proposals`, `evidence`, `audit`) | **`Discover`** (`register_root`, `presaturate`, `upsert_target`, `check_drift` + `include_untracked` + `manifest_path`, `sync_proposals`, `register_source`, `update_source`, `mark_source_dormant`, `retire_source`) |
| **2. Core Memory (L1/L2)** | **`Recall`** (unified memories + targets + sources search, L2 `ids`/`payload`, bi-temporal `as_of`) | **`Record`** (4-way `auto_check` -> `ADD / REINFORCE / SUPERSEDE / NOOP`, `override`, `pin`/`unpin`, `archive`/`restore`, `batch`) |
| **3. Evolution Gate** | **`Reflect`** (`diagnose` read-only worklist, `propose` 4-way proposal admission with `patch_rev`, `evidence` independent typed votes) | **`Resolve`** (`approve` / `reject` / `revert` single proposal, or `mode="settle_quorum"` with `dry_run`, deterministic lint, 3-way unified diff apply, and pre-write snapshots) |

### Declarative Quorum Policy (`policy_file`)
Loaded from YAML or Markdown YAML frontmatter (`--- ... ---`), zero hardcoded filenames in Go:
- `rolling_window_days` (default `30`), `objection_timeout_days` (default `14`), `max_diff_lines_default` (default `200`).
- `risk_classes`: per-class `quorum`, `require_verified`, `cooldown_days`, `max_diff_lines`, `human_only`.
- `path_rules`: `**/`-capable globs assigning stricter `risk_class` or `protected: true`.
- `lifecycle.quorum_live_apply` defaults to **`false`** so new deployments start in shadow dry-run mode safely.

### Deterministic Memory Ranking Formula

$$\text{rank\_score} = \left( 0.7 \cdot \text{norm\_bm25} + 0.3 \cdot \text{scope\_boost} \right) \cdot \text{confidence} \cdot \ln(1 + \text{hit\_count}) \cdot e^{-\lambda \cdot \Delta t_{\text{days}}} \cdot \frac{1}{1 + 0.5 \cdot \text{override\_count}}$$

---

## 5. Security & Transport Parity

- **Path Confinement (`confinedPath`):** Resolves symlinks with `filepath.EvalSymlinks` on both root and target paths; rejects `../` traversal and symlink escapes.
- **Read-Only vs Write-Target Separation:** `Resolve` strictly refuses writes or reverts inside any `scan_only` root.
- **Deterministic Patch Linter:** Rejects secrets (AWS, GitHub, OpenAI, Google, Slack, PEM private keys), PII (US SSN, Luhn payment cards), prompt-injection markers / BiDi overrides, and diffs exceeding `max_diff_lines`.
- **HTTP Network & Privilege Separation:** `GET /healthz` + `POST /v1/{catalog|recall|record|discover|reflect|resolve}`; loopback default (`127.0.0.1:8765`), mandatory Bearer token for non-loopback binds, optional `SIDERA_ADMIN_TOKEN` restricting `/v1/resolve`.
- **MCP Privilege Option:** `sidera mcp --disable-resolve` omits `sidera_resolve` on worker sessions while leaving it enabled for Guardian / operator sessions.

---

## 6. Roadmap

| Phase | Scope | Status |
| :--- | :--- | :--- |
| **v0.1 — Core MVP** | Public `pkg/memory.Engine` (6 verbs), SQLite WAL/JSONB/FTS5+trigram across memories+targets+sources, `scan_roots` vs `write_roots`, blank-slate `presaturate`, Path B `source_registry`, thin Stdio MCP + HTTP REST + CLI | **Implemented** |
| **v0.2 — Quorum, Markdown SoT & Rollback** | `promotion_policy: quorum`, declarative `policy_file` (YAML/Markdown frontmatter), `proposal_evidence` + proposal 4-way admission (`patch_rev`), pure-Go unified diff (3-way offset + lint), `Resolve(mode="settle_quorum", dry_run)`, pre-write snapshots + `revert`, `untracked` drift + `manifest.json`, rebuildable Markdown `proposal_store` (`sync_proposals`), Guardian docs, Linux `statfs` local-disk guard | **Implemented** |
| **v0.3 — Distribution & Optional Semantic Boost** | Streamable HTTP `/mcp`, n8n workflow templates, optional local embeddings (`sqlite-vec` / ONNX / Ollama) via `Recall.Options`, GoReleaser binaries | Planned |
