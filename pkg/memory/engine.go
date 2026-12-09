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
	// historical version as_of lookups) and optionally matching indexed targets and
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

	// Resolve is the governance execution gate supporting:
	// (1) Human operators (human_review, pr_only, Tier 2 protected paths), and
	// (2) Guardian background agent sessions within declarative policy bounds.
	// Also supports one-step rollback via decision="revert" using pre-write snapshots.
	Resolve(ctx context.Context, req ResolveRequest) (ResolveResponse, error)

	// Write is the unified single-call document add/update path (#210): derives
	// diff and change_kind automatically, evaluates the root's policy, and either
	// applies immediately (with snapshot, per-target cross-machine lock, and
	// audit trail), queues a pending proposal, or refuses before mutating.
	Write(ctx context.Context, req WriteRequest) (WriteResponse, error)

	// Watch blocks until new store events (direct applies, pending proposals,
	// reverts, or cross-machine usage signals) arrive after req.Cursor, or until
	// req.TimeoutSeconds elapses — enabling zero-polling background maintenance.
	Watch(ctx context.Context, req WatchRequest) (WatchResponse, error)

	// Close releases underlying database resources.
	Close() error
}
