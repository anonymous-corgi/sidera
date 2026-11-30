package memory

import "context"

// Engine is the canonical, host-agnostic memory and knowledge atlas contract.
// MCP, HTTP REST, and CLI adapters are thin, stateless wrappers over these
// six orthogonal verbs. New capabilities evolve via backwards-compatible fields
// in the Request/Response envelopes.
type Engine interface {
	// Catalog reads the L0 discovery atlas (scopes, scan/write roots, indexed
	// targets, registered external/task sources, pending proposals) or detailed
	// metadata views (roots, targets, sources, proposals, evidence, audit).
	// Strictly read-only.
	Catalog(ctx context.Context, req CatalogRequest) (CatalogResponse, error)

	// Recall retrieves relevant memories (L1 ranked summaries, L2 payloads,
	// bi-temporal as_of lookups) and optionally matching indexed targets and
	// registered external/task sources in one unified query.
	Recall(ctx context.Context, req RecallRequest) (RecallResponse, error)

	// Record writes and evolves memories using 4-way admission (ADD, REINFORCE,
	// SUPERSEDE, NOOP), override feedback, pin/unpin, archive/restore, or batch.
	Record(ctx context.Context, req RecordRequest) (RecordResponse, error)

	// Discover updates Sidera's map of the host world: registering scan/write
	// roots, blank-slate presaturate scans, incremental target indexing, drift
	// detection (including untracked files & manifest.json), syncing Markdown
	// proposals/evidence into local SQLite, and registering external sources.
	Discover(ctx context.Context, req DiscoverRequest) (DiscoverResponse, error)

	// Reflect provides a read-only diagnostic worklist for an AI Maintenance
	// Conversation Session, manages proposal-level 4-way admission (mode="propose"),
	// and records independent typed session evidence (mode="evidence").
	Reflect(ctx context.Context, req ReflectRequest) (ReflectResponse, error)

	// Resolve is the governance execution gate supporting three actors:
	// (1) Human operator, (2) Guardian background agent session within policy
	// bounds, and (3) Deterministic quorum settlement (mode="settle_quorum").
	// Also supports one-step rollback via decision="revert" using pre-write snapshots.
	Resolve(ctx context.Context, req ResolveRequest) (ResolveResponse, error)

	// Close releases underlying database resources.
	Close() error
}
