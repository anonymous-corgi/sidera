# RFC-001: Sidera — Host-Agnostic, Federated Agent Memory & Knowledge Atlas

| Field | Value |
| :--- | :--- |
| **RFC** | `001` (Final v0.1 Spec) |
| **Status** | `Accepted` (Implemented in v0.1) |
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
1. **Blank-Slate Cold Start & Presaturate Litmus Test:** Zero hardcoded host paths or workspace conventions. Day-1 bootstrap uses `Discover(mode="presaturate")` through the exact same pipeline that tracks incremental workspace growth on Day 300.
2. **Two Explicit Directory Categories:** Separates read-only `scan_roots` (`scan_only`) from writable `write_roots` (`write_target` / `read_write`) with explicit per-root `promotion_policy`.
3. **Unified Atlas Indexing:** Indexes **memories** (`memories`), **host skills/rules/domains/knowledge docs** (`knowledge_targets`), and **externally-managed task tables** (`source_registry`) with FTS5 (`unicode61` + CJK `trigram`) so one `Recall` finds all relevant layers.
4. **Federated External / Self-Managed Tables (Path B):** Agents, skills, and n8n own and manage their own task-specific tables (e.g., a shopping `clothes_sizing.db`, CSV files, or n8n Data Tables). Sidera registers their metadata, schema, location, and access hints without duplicating external rows or running risky dynamic DDL inside its own DB.
5. **AI-Session-Driven Metabolism:** Sidera never blindly deletes memories via dumb cron scripts. `Reflect(mode="diagnose")` is strictly read-only and hands an actionable diagnostic worklist to a dedicated **Maintenance Conversation Session** (`examples/prompts/maintenance-session.md`) to evaluate with real semantic judgment; high-impact writes pass through the privileged `Resolve` gate.
6. **Go-First Core API + Thin Wrappers:** `pkg/memory.Engine` defines 6 orthogonal, privilege-aligned verbs (`Catalog`, `Recall`, `Record`, `Discover`, `Reflect`, `Resolve`). MCP, HTTP REST (`POST /v1/{verb}`), and CLI contain zero business logic.

---

## 2. System Architecture

```mermaid
flowchart TD
    subgraph Adapters["Thin Transport Wrappers (Zero Business Logic)"]
        MCP["MCP Server (Stdio - 6 Tools)"]
        HTTP["HTTP REST API (POST /v1/{verb} + /healthz)"]
        CLI["Cobra CLI (Human Review / Admin / Scripts)"]
        GoLib["Embedded Go Callers (sidera.Open)"]
    end

    subgraph Contract["Public Go Engine API (6 Orthogonal Verbs)"]
        Engine["pkg/memory.Engine: Catalog | Recall | Record | Discover | Reflect | Resolve"]
    end

    subgraph Core["Internal Core Engine (100% Host-Agnostic)"]
        Atlas["Atlas & Discovery (Roots + Targets + External Sources)"]
        MemStore["Hybrid Memory Store (4-Way Admission + Bi-Temporal + FTS5/Trigram)"]
        Diag["Read-Only Reflection Diagnostics & Proposal Queue"]
        Gate["Privileged Resolve Gate (Confined Write Roots + Audit)"]
    end

    subgraph Storage["Storage & Federated Layer"]
        DB["Single SQLite DB (WAL + JSONB + FTS5 + Trigram)"]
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
    Engine --> Diag
    Engine --> Gate

    Atlas --> DB
    Atlas --> ScanFS
    Atlas --> ExtTables
    MemStore --> DB
    Diag --> DB
    Gate --> DB
    Gate --> WriteFS
```

---

## 3. Data Model & SQLite Schema (SQLite 3.45+)

- **Write pool (`RW`)**: `MaxOpenConns(1)`, DSN pragmas: `journal_mode(WAL)`, `busy_timeout(5000)`, `foreign_keys(ON)`, `synchronous(NORMAL)`.
- **Read pool (`RO`)**: `MaxOpenConns(4)`, DSN pragmas: `mode=ro`, `query_only(ON)`, `busy_timeout(3000)`.
- **Core tables** (implemented in `internal/db/migrations.go`):
  1. `knowledge_roots` (`root_id`, `abs_path`, `access_mode: scan_only|write_target|read_write`, `default_role`, `promotion_policy`, `origin`, `status`)
  2. `knowledge_targets` (`target_id`, `root_id`, `rel_path`, `role`, `scope`, `title`, `summary`, `tags_json`, `content_hash`, `promotion_policy`, `status`)
  3. `source_registry` (`source_id`, `scope`, `kind`, `provider`, `location`, `description`, `when_to_use`, `field_spec_json`, `access_hint`, `meta_json`, `status`, `last_referenced_at`)
  4. `memories` (`id`, `scope`, `source_id`, `memory_type`, `title`, `summary`, `tags_json`, `entities_json`, `payload_jsonb BLOB NOT NULL` written via `jsonb(?)` & read via `json(payload_jsonb)`, `status`, `pinned`, `confidence`, `hit_count`, `override_count`, `valid_from`, `valid_until`, `superseded_by`, `source_ref`, `last_used_at`, `expires_at`)
  5. `proposals` (`proposal_id`, `kind: promote_to_target|merge_memories|retire_source|flag_suspect|custom`, `scope`, `target_ref`, `summary`, `rationale`, `payload_json`, `evidence_ids_json`, `status`, `resolved_at`, `resolved_by`, `resolution_note`)
  6. `audit_events` (`event_id`, `event_type`, `entity_type`, `entity_id`, `actor`, `before_json`, `after_json`, `created_at`)
- **Unified FTS5 Indexes**: `memories_fts`, `targets_fts`, `sources_fts` (`unicode61 remove_diacritics 2`) plus optional `*_fts_trigram` (`trigram`, enabled by default) with automatic `AFTER INSERT / UPDATE / DELETE` triggers and parameterized `LIKE` fallback for 1–2 rune CJK terms.

---

## 4. The 6 Orthogonal Verbs (Privilege-Aligned Matrix)

| Layer | Read / Diagnose (Safe) | Write / Execute |
| :--- | :--- | :--- |
| **1. World Atlas (L0)** | **`Catalog`** (`l0`, `roots`, `targets`, `sources`, `proposals`, `audit`) | **`Discover`** (`register_root`, `presaturate`, `upsert_target`, `check_drift`, `mark_missing`, `register_source`, `update_source`, `mark_source_dormant`, `retire_source`) |
| **2. Core Memory (L1/L2)** | **`Recall`** (unified memories + targets + sources search, L2 `ids`/`payload`, bi-temporal `as_of`) | **`Record`** (4-way `auto_check` -> `ADD / REINFORCE / SUPERSEDE / NOOP`, `override`, `pin`/`unpin`, `archive`/`restore`, `batch`) |
| **3. Evolution Gate** | **`Reflect`** (`diagnose` read-only worklist + `propose` pending draft) | **`Resolve`** (`approve` / `reject` pending proposals; confined `write_roots` execution) |

### Deterministic Memory Ranking Formula

$$\text{rank\_score} = \left( 0.7 \cdot \text{norm\_bm25} + 0.3 \cdot \text{scope\_boost} \right) \cdot \text{confidence} \cdot \ln(1 + \text{hit\_count}) \cdot e^{-\lambda \cdot \Delta t_{\text{days}}} \cdot \frac{1}{1 + 0.5 \cdot \text{override\_count}}$$

- `pinned = 1` sets $\lambda = 0$ (zero decay) and exempts the memory from stale diagnostics.
- `scope_boost`: `1.5` exact scope match, `1.15` prefix match, `1.0` global/unspecified.

---

## 5. Lifecycle State Machine

```mermaid
stateDiagram-v2
    [*] --> candidate: "ADD (status=candidate)"
    [*] --> active: "ADD (default)"
    candidate --> active: "REINFORCE (hit_count >= 2)"
    active --> active: "REINFORCE (hit_count += 1, confidence += 0.05)"
    active --> superseded: "SUPERSEDE (valid_until = now, superseded_by = new_id)"
    candidate --> superseded: "SUPERSEDE"
    active --> promoted: "Resolve approve promote_to_target"
    active --> archived: "Record op=archive (via Maintenance Session or user)"
    candidate --> archived: "Record op=archive"
    archived --> active: "Record op=restore"
```

---

## 6. Security & Transport Parity

- **Path Confinement (`confinedPath`):** Resolves symlinks with `filepath.EvalSymlinks` on both root and target paths; rejects `../` traversal and symlink escapes.
- **Read-Only vs Write-Target Separation:** `Resolve(promote_to_target)` strictly refuses writes into any `scan_only` root.
- **HTTP Network & Privilege Separation:**
  - `GET /healthz` + `POST /v1/{catalog|recall|record|discover|reflect|resolve}`.
  - Defaults to `127.0.0.1:8765`; refuses non-loopback bind unless `SIDERA_HTTP_TOKEN` is set.
  - Constant-time Bearer verification (`subtle.ConstantTimeCompare`).
  - Optional `SIDERA_ADMIN_TOKEN` restricts `/v1/resolve` separately from normal agent/n8n callers.
- **MCP Privilege Option:** `sidera mcp --disable-resolve` omits `sidera_resolve` so proposals can only be approved via CLI or admin HTTP token.

---

## 7. Roadmap

| Phase | Scope | Status |
| :--- | :--- | :--- |
| **v0.1 — Core MVP** | Public `pkg/memory.Engine` (6 verbs), SQLite WAL/JSONB/FTS5+trigram across memories+targets+sources, `scan_roots` vs `write_roots`, blank-slate `presaturate`, Path B `source_registry`, AI-session `Reflect` diagnostics, privileged `Resolve`, thin Stdio MCP + HTTP REST + CLI, Maintenance Session prompt | **Implemented** |
| **v0.2 — Federation & Distribution** | Streamable HTTP `/mcp` mount inside `sidera serve`, importable n8n workflow JSON templates, GoReleaser multi-platform binaries + Homebrew tap | Planned |
| **v0.3 — Optional Semantic Boost** | Optional local embeddings (`sqlite-vec` / ONNX / Ollama) fused into `Recall` via `Options` without adding new verbs | Planned |
