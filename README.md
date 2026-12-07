# Sidera

**Host-agnostic, federated agent memory & knowledge atlas in a single static Go binary.**

Sidera (*Latin: stars / constellations*) gives AI agents, coding assistants, self-evolving agent frameworks, and automation workflows (such as n8n) durable, structured, searchable memory backed by embedded SQLite (`WAL` + `JSONB` + `FTS5` with CJK `trigram` support)—with **zero external databases, zero hardcoded workspace paths, and zero required LLM API keys**.

---

## Core Philosophy

1. **Blank-Slate Cold Start & Presaturate Litmus Test:** Sidera ships empty with zero hardcoded directory conventions. Bootstrap any workspace on Day 1 via `Discover(mode="presaturate")` using the exact same discovery pipeline that tracks organic growth months later.
2. **Two Explicit Directory Categories:** Separates read-only `scan_roots` (where existing repos, notes, and docs live) from `write_roots` (where distilled skills, rules, and knowledge are allowed to be promoted).
3. **Unified Atlas Over Everything:** Indexes **memories**, **host skills/rules/knowledge docs**, and **externally-managed task tables** (agent-created SQLite/CSV tables or n8n Data Tables) in one FTS5 + CJK `trigram` engine.
4. **Federated External Tables (Path B) & Optional Markdown SoT:** Agents, skills, and n8n own their own tables; Sidera registers their metadata and access hints. Optionally, `proposal_store` stores proposals (`proposals/<id>.md`) and pre-write snapshot mirrors (`snapshots/<id>--rev<N>.json`) on any synced volume, making `knowledge_targets` and `proposals` rebuildable from disk. **Recovery boundary:** L1 `memories` (including supersession history), `recall_logs`, `target_stats`, and `audit_events` live **only** in local `memory.db` and require regular SQLite backups (`VACUUM INTO` / `.backup`). (Hand-written proposal Markdown files must place section headings `## Problem` / `## Patch` / `## Discussion` and code fences at column 0 so unified diff context lines can never close a block or switch sections.)
5. **Two Governance Modes for `Resolve`:**
   - **Human operator** (`human_review` / `pr_only` / Tier 2 `protected` paths and deletes, verified against configured `governance.human_actors`)
   - **Guardian background agent session** (`promotion_policy: guardian`, declarative default-deny `policy_file`, `examples/prompts/maintenance-session.md`, unified diff apply, pre-write snapshots, and one-step `revert`)
6. **Go-First `Engine` API + Thin Wrappers:** One public Go interface (`pkg/memory.Engine`) with **6 orthogonal verbs** wrapped thinly by Stdio MCP, HTTP REST (`POST /v1/{verb}`), and CLI.

> **SQLite Placement & Single Live-Writer Host Contract:** Always keep `database.path` (`memory.db`) on **local disk**. SQLite WAL relies on shared memory and byte-range locks that are unsafe on network/FUSE filesystems (NFS, SMB/CIFS, FUSE, cloud-sync mounts). On Linux, Sidera resolves symlinks and checks `statfs` on startup, refusing network/FUSE mounts unless `--allow-network-fs` / `database.allow_network_fs: true` is explicitly set.
> When sharing a `proposal_store` directory across multiple machines, any host may read or run `--dry-run` (with `patch_sha` integrity binding and CAS write-back), while **live mutating writes** (`resolve --approve --apply-write`, `revert`) should run on **one designated live-writer host** (paired with pre-rename `pre_sha` verification and `O_EXCL` snapshot mirrors as defense-in-depth).

---

## The 6 Orthogonal Verbs

| Layer | Read / Diagnose (Safe) | Write / Mutate |
| :--- | :--- | :--- |
| **1. World Atlas (L0)** | **`Catalog`** — L0 map, roots, targets, sources, proposals, audit | **`Discover`** — `register_root` (with `exclude_paths`), `presaturate`, `upsert_target`, `check_drift` (`--untracked`, `--manifest`, `--exclude`), `sync_proposals`, `register_source` |
| **2. Core Memory (L1/L2)** | **`Recall`** — Unified FTS5/CJK search across memories + targets + sources, historical version lookup (`as_of`) | **`Record`** — 4-way admission (`ADD / REINFORCE / SUPERSEDE / NOOP`), `override`, `pin`, `archive`, `restore`, atomic `batch` |
| **3. Evolution Gate** | **`Reflect`** — Read-only diagnostics (`diagnose`), proposal 4-way admission (`propose`), target feedback (`feedback`), dismissals (`dismiss`) | **`Resolve`** — Governance gate for Human & Guardian Agent (`--approve`, `--reject`, `--dry-run`, `--skip-sync`, `--allow-protected`) + one-step snapshot `revert` (`--force`) |

---

## Quick Start

### Build from Source (Go 1.27+, zero CGo)
```bash
go build -o sidera ./cmd/sidera
```

### 1. Initialize & Presaturate Any Workspace
```bash
./sidera init
./sidera doctor
./sidera discover --presaturate ~/my-workspace --access-mode scan_only
./sidera catalog
```

### 2. Record & Recall Memories (English + CJK)
```bash
./sidera record --scope domain:shopping --title "Jacket sizing" \
  --summary "Brand X Medium sleeves run short; choose Large next time." --tag clothes --tag sizing

./sidera recall "Jacket sizing" --payload
```

### 3. Governed File Evolution (Shadow Dry-Run & One-Step Revert)
```bash
# Sync Markdown proposals and snapshot mirrors into local SQLite index
./sidera discover --sync-proposals

# Preview and apply a Tier 1 proposal as a Guardian session
# (CLI --dry-run opens SQLite read-only with zero logical DB/audit/Markdown/lock writes;
# note that SQLite WAL may still create empty -wal/-shm coordination sidecars next to memory.db.
# Run `sidera doctor` first after editing memory.yaml.)
./sidera resolve P-20261129-doc-fix --approve --apply-write --dry-run \
  --rev 1 --patch-sha <patch_sha> --actor guardian-agent
./sidera resolve P-20261129-doc-fix --approve --apply-write \
  --rev 1 --patch-sha <patch_sha> --actor guardian-agent

# Preview or approve a Tier 2 / protected proposal explicitly (on guardian roots,
# pin --rev and --patch-sha from `sidera reflect` pending_proposals[] and pass
# an explicit --actor listed in governance.human_actors; never export a human
# identity in $SIDERA_ACTOR)
./sidera resolve P-20261129-rule-fix --approve --allow-protected --apply-write --dry-run \
  --rev 1 --patch-sha <patch_sha> --actor your-handle
./sidera resolve P-20261129-rule-fix --approve --allow-protected --apply-write \
  --rev 1 --patch-sha <patch_sha> --actor your-handle

# Roll back any applied file write in one step using its pre-write snapshot
# (captures a pre-revert safety snapshot; --force overrides status/post_sha guards on guardian/human_review roots for human operators)
./sidera revert P-20261129-doc-fix --actor your-handle
```
*(Live Tier 1 writes are disabled by default via `lifecycle.guardian_live_apply: false`. Set `SIDERA_REQUIRE_CONFIG=1` in automation to fail closed if no `memory.yaml` is loaded. All relative paths in `memory.yaml` — including `database.path`, `curation.file`, `proposal_store.dir`, root `path`, and `policy_file` — resolve against `memory.yaml`'s directory, not the caller's working directory.)*

### 4. Guardian Mode Governance
For single-operator or small-team setups where an explicitly launched **Guardian Maintenance Session** curates metadata (Tier 0) and reviews/applies Tier 1 proposals while Tier 2 protected paths and deletes stay human-only:

1. Start from [examples/configs/guardian.yaml](examples/configs/guardian.yaml) and [examples/policies/guardian-policy.yaml](examples/policies/guardian-policy.yaml).
2. Add your operator identity under `governance.human_actors` (inverted default: only listed actors count as human; set `SIDERA_ACTOR` only to agent identities like `guardian-agent` or `worker-1`, never a `human_actors` handle). Non-human actor names containing the reserved words `guardian` or `maintenance` are treated as Guardian identities (and `governance.human_actors` is always checked first, so a configured human handle such as `maintenance-lead` still counts as human).
3. Declare explicit default-deny `path_rules` globs in `policy_file` for Tier 1 paths (`docs/**`, `skills/**`) and `protected: true` for Tier 2 paths (`rules/**`, `standards/**`, `INDEX.md`). Policy files are parsed strictly (`KnownFields`: only `max_diff_lines_default`, `risk_classes` with `max_diff_lines`/`max_added_lines`/`max_removed_lines`/`human_only`, `path_rules`, and `change_kind_floors`). If a `policy_file` omits `risk_classes`, built-in defaults cap `fact_fix` at 120 lines, `pitfall` at 150 lines, `skill` at 200 lines, and mark `delete` as `human_only: true`.
   - **Upgrading from older configs/policies:** Before swapping binaries, remove any retired quorum/evidence keys (`promotion_policy: quorum`, `lifecycle.quorum_live_apply`, `proposal_store.evidence_subdir`, and `quorum` / `require_verified` / `cooldown_days` / `min_distinct_task_types` / `rolling_window_days` / `objection_timeout_days` in `policy_file`), which are strictly rejected at load (exit code `2`). Pre-v4/v6 SQLite rows with retired policies migrate automatically to `read_only` (then take their declared policy from `memory.yaml`).
4. Run `sidera doctor` to verify all resolved paths, config invariants, and every root's `policy_file`, test read-only shadow dry-runs (`resolve ... --approve --apply-write --dry-run`), and then set `lifecycle.guardian_live_apply: true`.
5. Keep `curation.file` versioned as your durable Tier 0 overlay. When unset, Sidera keeps using `<config_dir>/curation.yaml` if it already exists, and otherwise defaults to `curation.yaml` next to `memory.db`. If you share one `memory.yaml` across machines with local per-machine DBs, set `curation.file` explicitly (relative values resolve against `memory.yaml`'s directory).
6. Follow [examples/prompts/maintenance-session.md](examples/prompts/maintenance-session.md) for Guardian CLI runs (Guardian approvals on `guardian` roots always pin `--rev` and `--patch-sha` from `sidera reflect`, refuse self-approval across all authors/revisers, require `--expect-post-sha <preview_post_sha>` from `--allow-fuzzy --dry-run` before any `--allow-fuzzy` live write, restrict non-human `revert` to guardian/maintenance actors who did not author the proposal, and hard-block Tier 2 paths and deletes).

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
Pass `--actor <worker-name>` (or set `SIDERA_ACTOR=<worker-name>` to a non-human agent identity) so worker proposals on `guardian` roots carry an attributed non-default author and can be reviewed/applied by Guardian sessions (without `--actor`, MCP defaults to `"mcp"` and proposals are marked `awaiting_human`). By default, `sidera mcp` runs in **safe worker mode** (5 tools: `sidera_resolve` is omitted, and privileged curation/root mutations on `sidera_discover` plus `dismiss`/`verified`/`clear_misleading` mutations on `sidera_reflect` are blocked). Pass `--enable-resolve` only on dedicated trusted operator/Guardian MCP sessions (or run privileged maintenance via CLI / `SIDERA_ADMIN_TOKEN` HTTP).

### 6. Run the HTTP REST API (for n8n & External Orchestrators)
```bash
export SIDERA_HTTP_TOKEN="your-secret-token"
export SIDERA_ADMIN_TOKEN="your-admin-token"   # Optional: binds /v1/resolve and privileged mutations separately
./sidera serve --listen 127.0.0.1:8765
```
All 6 verbs map 1:1 to `POST /v1/{catalog|recall|record|discover|reflect|resolve}` plus `GET /healthz`. When `SIDERA_ADMIN_TOKEN` is set, worker `SIDERA_HTTP_TOKEN` callers are blocked from `/v1/resolve`, from privileged `/v1/discover` & `/v1/reflect` mutations (`upsert_target` curation, `register_root`/`retire_root`/`mark_missing`, `dismiss`, `verified`/`clear_misleading`), and from impersonating `governance.human_actors`.

### 7. CLI Exit Codes
Sidera returns semantic exit codes for scripting and agent automation: `0` success, `1` internal/IO error, `2` usage/validation/policy-config error, `3` not found, `4` policy/auth forbidden, `5` conflict (`base_sha` divergence requiring rebase or `--allow-fuzzy`, `patch_rev`/`patch_sha` mismatch, or snapshot/CAS conflict).

### 8. Recovery Boundary, Schema Upgrades & Rollback
**Recovery boundary (what can be rebuilt vs. what must be backed up):**
- **Rebuildable from disk/config:** config-declared `knowledge_roots` (from `memory.yaml`), `knowledge_targets` + `knowledge_links` (from workspace files + `curation.yaml` via `sidera discover`), and `proposals` / `file_snapshots` (from `proposal_store` via `sidera discover --sync-proposals`). After a shared `curation.yaml` overlay is lost, run the first `sidera discover` on the machine that curated last.
- **SQLite-only source of truth (back up `memory.db`!):** L1 `memories` (including supersession history), runtime-registered `knowledge_roots` (added via `--register-root` or `discover --presaturate <path>` outside `memory.yaml`), `source_registry`, `recall_logs` / `recall_impressions`, `target_stats`, `target_feedback_events`, `diagnose_dismissals`, and `audit_events` live solely in `memory.db`. Back up `memory.db` periodically using SQLite online backup (`sqlite3 memory.db "VACUUM INTO 'memory.backup.db';"`).

Sidera tracks SQLite schema versions via `PRAGMA user_version` (currently `v7`, which removes the retired `proposal_evidence` table and `proposals.last_evidence_at` column) and refuses to open a database created by a newer binary (no silent downgrade). Before any destructive schema upgrade, Sidera automatically writes and verifies a consistent SQLite backup next to the database via `VACUUM INTO` (`<db>.pre-v4.bak` before rebuilding pre-v4 `knowledge_targets`, which also sets `needs_presaturate` until an unfiltered clean `sidera discover` completes; and `<db>.pre-v7.bak` before dropping `proposal_evidence` / `proposals.last_evidence_at` on `v4`–`v6` databases). Existing backups are reused only when verified readable and identical to the current source database; if a database steps back, receives new writes, and upgrades again, the previous backup is archived to `<db>.pre-v<N>.<UTC>.bak` and a fresh verified backup is published.

Choose the rollback recipe that matches the binary you are returning to (do **not** mix the two):

**A. Roll back to a pre-v4 binary (restores the automatic `.pre-v4.bak` backup):**
```bash
# 1. Stop any running sidera serve / mcp processes using memory.db
# 2. Copy the current memory.db aside before replacing it
cp ~/.local/share/sidera/memory.db ~/.local/share/sidera/memory.db.rollback-aside
# 3. Restore your pre-migration memory.yaml (removing newer config keys such as `governance:` that older strict binaries reject)
# 4. Replace memory.db with the pre-v4 backup and remove stale WAL/SHM sidecars
rm -f ~/.local/share/sidera/memory.db-wal ~/.local/share/sidera/memory.db-shm
cp ~/.local/share/sidera/memory.db.pre-v4.bak ~/.local/share/sidera/memory.db
# 5. Verify with the pre-v4 sidera binary
./sidera doctor
```

**B. Roll back from schema `v7` to a `v6` binary:**
- **Keep all data written since the upgrade (in-place step-back — pre-v7 tables only):**
  This route applies **only** when the database's table definitions predate `v7` (check first — must return a non-zero integer):
  ```bash
  sqlite3 ~/.local/share/sidera/memory.db "SELECT instr(sql, '''quorum''') FROM sqlite_master WHERE name = 'knowledge_roots';"
  ```
  If that returns `0` (a database created fresh at `v7`, or a pre-v4 database rebuilt directly by a `v7` binary), a `v6` binary cannot open it: delete the local DB if it is a rebuildable worker index (rebuilt via `sidera discover --sync-proposals`), or stay on `v7`. When it returns non-zero:
  ```bash
  # 1. Stop any running sidera serve / mcp processes using memory.db
  # 2. Copy the current memory.db aside first
  cp ~/.local/share/sidera/memory.db ~/.local/share/sidera/memory.db.v7-aside
  # 3. Re-add the dropped column and step user_version back to 5 so the v6 binary re-creates proposal_evidence cleanly
  sqlite3 ~/.local/share/sidera/memory.db "ALTER TABLE proposals ADD COLUMN last_evidence_at TEXT; PRAGMA user_version = 5;"
  # 4. Run doctor with the v6 sidera binary (re-creates proposal_evidence and stamps user_version = 6)
  ./sidera doctor
  ```
- **Nothing written since the upgrade (restore automatic `.pre-v7.bak`):** Use this only for the `<db>.pre-v7.bak` written by the specific upgrade being undone. Stop Sidera, remove stale `-wal`/`-shm` sidecars, replace `memory.db` with `<db>.pre-v7.bak`, and run `./sidera doctor` with the v6 binary.

### 9. Use Directly as a Go Library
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
- Guardian config + policy: [examples/configs/guardian.yaml](examples/configs/guardian.yaml), [examples/policies/guardian-policy.yaml](examples/policies/guardian-policy.yaml)
- Workspace + n8n federated config: [examples/configs/workspace-federated.yaml](examples/configs/workspace-federated.yaml)
- Guardian / Maintenance Conversation Session SOP: [examples/prompts/maintenance-session.md](examples/prompts/maintenance-session.md)

## License
[MIT](LICENSE)
