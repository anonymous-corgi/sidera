# Sidera

**Host-agnostic, federated agent memory & knowledge atlas in a single static Go binary.**

Sidera (*Latin: stars / constellations*) gives AI agents, coding assistants, and automation workflows (such as n8n) durable, structured, searchable memory backed by embedded SQLite (`WAL` + `JSONB` + `FTS5` with CJK `trigram` support)—with **zero external databases, zero hardcoded workspace paths, and zero required LLM API keys**.

---

## Core Philosophy

1. **Blank-Slate Cold Start & Presaturate Litmus Test:** Sidera ships empty with zero hardcoded directory conventions. Bootstrap any workspace on Day 1 via `Discover(mode="presaturate")` using the exact same discovery pipeline that tracks organic growth months later.
2. **Two Explicit Directory Categories:** Separates read-only `scan_roots` (where existing repos, notes, and docs live) from `write_roots` (where distilled skills, rules, and knowledge are allowed to be promoted).
3. **Unified Atlas Over Everything:** Indexes **memories**, **host skills/rules/knowledge docs**, and **externally-managed task tables** (agent-created SQLite/CSV tables or n8n Data Tables) in one FTS5 + CJK `trigram` engine.
4. **Federated, Not Monolithic (Path B Tables):** Agents, skills, and n8n own and manage their own task-specific tables (e.g. a shopping `clothes_sizing.db` or an n8n `email_triage_log`). Sidera registers their metadata, schema, and access hint so future sessions instantly recall *where* they live and *when* to query them.
5. **AI-Session-Driven Metabolism:** Sidera never blindly deletes memories with naive scripts. `Reflect(mode="diagnose")` produces a read-only worklist for a dedicated **Maintenance Conversation Session** (`examples/prompts/maintenance-session.md`) to review with real semantic understanding, while high-impact promotions pass through the privileged `Resolve` gate.
6. **Go-First `Engine` API + Thin Wrappers:** One public Go interface (`pkg/memory.Engine`) with **6 orthogonal verbs** wrapped thinly by Stdio MCP, HTTP REST (`POST /v1/{verb}`), and CLI.

---

## The 6 Orthogonal Verbs

| Layer | Read / Diagnose (Safe) | Write / Mutate |
| :--- | :--- | :--- |
| **1. World Atlas (L0)** | **`Catalog`** — L0 map, roots, targets, sources, proposals, audit | **`Discover`** — `register_root`, `presaturate`, `upsert_target`, `check_drift`, `register_source` |
| **2. Core Memory (L1/L2)** | **`Recall`** — Unified FTS5/CJK search across memories + targets + sources, `as_of` | **`Record`** — 4-way admission (`ADD / REINFORCE / SUPERSEDE / NOOP`), `override`, `pin`, `archive`, `batch` |
| **3. Evolution Gate** | **`Reflect`** — Read-only diagnostic worklist + `propose` | **`Resolve`** — Privileged human/admin gate (`approve` / `reject`) |

---

## Quick Start

### Build from Source (Go 1.24+, zero CGo)
```bash
go build -o sidera ./cmd/sidera
```

### 1. Initialize a Blank-Slate Workspace
```bash
./sidera init
./sidera doctor
```

### 2. Presaturate Any Directory (Zero Hardcoding)
```bash
./sidera discover --presaturate ~/my-workspace --access-mode scan_only
./sidera catalog
```

### 3. Record & Recall Memories (English + CJK)
```bash
./sidera record --scope domain:shopping --title "Jacket sizing" \
  --summary "Brand X Medium sleeves run short; choose Large next time." --tag clothes --tag sizing

./sidera recall "Jacket sizing" --payload
```

### 4. Connect to an MCP Client (Antigravity / Claude Code / Cursor)
```json
{
  "mcpServers": {
    "sidera": {
      "command": "/path/to/sidera",
      "args": ["mcp", "--config", "/path/to/memory.yaml"]
    }
  }
}
```
Pass `--disable-resolve` to enforce CLI/admin-only approval of proposals.

### 5. Run the HTTP REST API (for n8n & External Orchestrators)
```bash
export SIDERA_HTTP_TOKEN="your-secret-token"
export SIDERA_ADMIN_TOKEN="your-admin-token"   # Optional: restricts /v1/resolve separately
./sidera serve --listen 127.0.0.1:8765
```
All 6 verbs map 1:1 to `POST /v1/{catalog|recall|record|discover|reflect|resolve}` plus `GET /healthz`:
```bash
curl -s -X POST http://127.0.0.1:8765/v1/recall \
  -H "Authorization: Bearer $SIDERA_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"query":"email triage","limit":5}'
```

### 6. Use Directly as a Go Library
```go
import (
    "context"
    "github.com/anonymous-corgi/sidera"
    "github.com/anonymous-corgi/sidera/pkg/memory"
)

cfg, _ := sidera.LoadConfig("memory.yaml")
eng, _ := sidera.Open(context.Background(), cfg)
defer eng.Close()

atlas, _ := eng.Catalog(context.Background(), memory.CatalogRequest{View: "l0"})
```

---

## Documentation & Examples
- Architecture specification: [docs/rfc-001-architecture.md](docs/rfc-001-architecture.md)
- Blank-slate config: [examples/configs/blank-slate.yaml](examples/configs/blank-slate.yaml)
- Workspace + n8n federated config: [examples/configs/workspace-federated.yaml](examples/configs/workspace-federated.yaml)
- Maintenance Conversation Session SOP: [examples/prompts/maintenance-session.md](examples/prompts/maintenance-session.md)

## License
[MIT](LICENSE)
