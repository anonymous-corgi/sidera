package mcpadapter

import (
	"context"
	"fmt"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const serverInstructions = `Sidera is a host-agnostic agent memory and knowledge atlas (7 worker tools by default; 9 tools when --enable-resolve is enabled for maintenance sessions).
Follow progressive disclosure:
1. sidera_catalog: Read L0 map (view="l0"), compact index (view="index"), roots, targets, sources, proposals, curation_history, or audit events.
2. sidera_recall: Retrieve ranked memories (with as_of and payload fetch), matching indexed skills/rules/domains/knowledge targets, and external/task sources.
3. sidera_record: Store or evolve L1 memories using 4-way admission (ADD, REINFORCE, SUPERSEDE, NOOP), override feedback, pin/unpin, or archive/restore.
4. sidera_discover: Presaturate workspaces, curate target metadata (upsert_target, remove_curation, rename_curation, restore_curation), check drift, sync proposal_store, recompute links/families, or register external tables (root lifecycle, promotion_policy, and repair_store_marker require --enable-resolve).
5. sidera_reflect: Pull read-only Maintenance diagnostics (mode="diagnose"), manage proposal-level 4-way admission (mode="propose"), report target feedback (mode="feedback": adopted|verified|misleading|clear_misleading), or manage maintenance dismissals/compaction (mode="dismiss" / mode="compact_signals" require --enable-resolve).
6. sidera_write: Add, update, or delete one document under a writable root with automatic diffing, locking, snapshotting, and policy enforcement.
7. sidera_revert: Revert an applied document change using its pre-write snapshot (permitted wherever the caller's write would apply directly).
8. sidera_resolve (--enable-resolve): Execute governed approve/reject/revert transitions for Guardian maintenance sessions.
9. sidera_watch (--enable-resolve): Block until new store events (direct_apply, proposal_pending, proposal_updated, proposal_reverted, curation_updated, signal_misleading, signal_zero_hit) arrive.`

// Options configures the thin MCP server adapter.
type Options struct {
	Version string
	Commit  string
	// EnableResolve opts into exposing sidera_resolve, sidera_watch, and
	// maintenance-only operations over MCP (off by default for worker safety).
	// writes over MCP (#97b). Default is false (safe for worker sessions).
	EnableResolve bool
	// DisableResolve explicitly disables sidera_resolve (backwards compatible;
	// takes precedence over EnableResolve).
	DisableResolve bool
	// DefaultActor sets the session's default caller identity when tool requests
	// omit actor (#136; e.g. "worker-1" via `sidera mcp --actor worker-1`).
	// Defaults to "mcp" if omitted.
	DefaultActor string
	// IsHumanActor reports whether a per-call actor matches a configured
	// governance.human_actors identity (#155a). If nil and eng is *engine.CoreEngine,
	// NewServer falls back to eng.IsHumanActor automatically.
	IsHumanActor func(string) bool
}

func isRestrictedTargetMutation(in memory.DiscoverRequest) bool {
	return engine.IsPrivilegedDiscoverRequest(in)
}

// NewServer constructs an MCP server exposing Sidera's 6 orthogonal Engine verbs
// with zero business logic inside the adapter.
func NewServer(eng memory.Engine, opts Options) *mcp.Server {
	ver := opts.Version
	if ver == "" {
		ver = "0.5.0"
	}
	implVer := ver
	if c := strings.TrimSpace(opts.Commit); c != "" && c != "unknown" {
		implVer = fmt.Sprintf("%s (%s)", ver, c)
	}
	sessionActor := strings.TrimSpace(opts.DefaultActor)
	if sessionActor == "" {
		sessionActor = "mcp"
	}
	resolveEnabled := opts.EnableResolve && !opts.DisableResolve
	isHumanFn := opts.IsHumanActor
	if isHumanFn == nil {
		if ce, ok := eng.(*engine.CoreEngine); ok {
			isHumanFn = ce.IsHumanActor
		}
	}
	// #155a: Humans do not type MCP JSON-RPC calls; refuse any per-call actor
	// matching governance.human_actors (or legacy "human") across all MCP tools.
	rejectHumanActor := func(actor string) error {
		a := strings.TrimSpace(actor)
		if a == "" {
			return nil
		}
		if strings.EqualFold(a, "human") || (isHumanFn != nil && isHumanFn(a)) {
			return fmt.Errorf("%w: MCP requests cannot use a human operator identity; pass an agent identity such as worker-1 or guardian-agent", memory.ErrForbidden)
		}
		return nil
	}

	s := mcp.NewServer(
		&mcp.Implementation{
			Name:    "sidera",
			Version: implVer,
		},
		&mcp.ServerOptions{
			Instructions: serverInstructions,
		},
	)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_catalog",
		Description: "Read Sidera's L0 knowledge atlas (scopes, scan/write roots, indexed targets, registered external/task tables, pending proposals) or inspect views: l0, index, roots, targets, sources, proposals, curation_history, audit.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.CatalogRequest) (*mcp.CallToolResult, memory.CatalogResponse, error) {
		out, err := eng.Catalog(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_recall",
		Description: "Search and retrieve ranked memories (with weighted FTS5/CJK trigram, decay, historical version lookup via as_of, L2 payload fetch), matching indexed host skills/rules/domains/knowledge targets (with version-family & skill grouping, explain), and registered external/task sources.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.RecallRequest) (*mcp.CallToolResult, memory.RecallResponse, error) {
		if err := rejectHumanActor(in.Actor); err != nil {
			return nil, memory.RecallResponse{}, err
		}
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = sessionActor
		}
		out, err := eng.Recall(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_record",
		Description: "Store or evolve memories via 4-way admission (auto_check -> ADD/REINFORCE/SUPERSEDE/NOOP), record override feedback, pin/unpin, archive/restore, or batch writes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.RecordRequest) (*mcp.CallToolResult, memory.RecordResponse, error) {
		if err := rejectHumanActor(in.Actor); err != nil {
			return nil, memory.RecordResponse{}, err
		}
		for _, item := range in.Batch {
			if err := rejectHumanActor(item.Actor); err != nil {
				return nil, memory.RecordResponse{}, err
			}
		}
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = sessionActor
		}
		out, err := eng.Record(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_discover",
		Description: "Map and curate the host environment: presaturate directories, curate targets (upsert_target, remove_curation, rename_curation, restore_curation), recompute links/families, check drift, sync Markdown proposals, register external tables, or (with --enable-resolve) register/retire roots and repair_store_marker.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.DiscoverRequest) (*mcp.CallToolResult, memory.DiscoverResponse, error) {
		if err := rejectHumanActor(in.Actor); err != nil {
			return nil, memory.DiscoverResponse{}, err
		}
		// Opus B1 + #132 + #186: restricted worker MCP sessions block privileged
		// target metadata mutations and registering new ad-hoc roots, while still
		// allowing presaturate on already-registered active roots or subfolders.
		if !resolveEnabled {
			if in.Options == nil {
				in.Options = map[string]any{}
			}
			in.Options["mcp_unprivileged"] = true
			if strings.EqualFold(strings.TrimSpace(in.Mode), "presaturate") && len(in.RootPaths) > 0 {
				wouldReg := true
				if ce, ok := eng.(*engine.CoreEngine); ok {
					wouldReg = ce.PresaturateWouldRegisterNewRoot(ctx, in.RootPaths)
				}
				if wouldReg {
					return nil, memory.DiscoverResponse{}, fmt.Errorf("%w: registering a new root requires guardian/admin privilege", memory.ErrForbidden)
				}
			}
			if isRestrictedTargetMutation(in) {
				if strings.EqualFold(strings.TrimSpace(in.Mode), "register_root") {
					return nil, memory.DiscoverResponse{}, fmt.Errorf("%w: registering a new root requires guardian/admin privilege", memory.ErrForbidden)
				}
				return nil, memory.DiscoverResponse{}, fmt.Errorf("%w: privileged root lifecycle, promotion_policy, or store marker mutations require guardian/admin privilege (--enable-resolve)", memory.ErrForbidden)
			}
		}
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = sessionActor
		}
		out, err := eng.Discover(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_reflect",
		Description: "Read-only diagnostic worklist (mode=diagnose), proposal-level 4-way admission (mode=propose), target usage/accuracy feedback (mode=feedback: adopted|verified|misleading|clear_misleading), or (with --enable-resolve) worklist dismissals (mode=dismiss) and signal/event compaction (mode=compact_signals).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.ReflectRequest) (*mcp.CallToolResult, memory.ReflectResponse, error) {
		if err := rejectHumanActor(in.Actor); err != nil {
			return nil, memory.ReflectResponse{}, err
		}
		if !resolveEnabled && engine.IsPrivilegedReflectRequest(in) {
			return nil, memory.ReflectResponse{}, fmt.Errorf("%w: maintenance reflect mutations (dismiss, compact_signals) require --enable-resolve maintenance session", memory.ErrForbidden)
		}
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = sessionActor
		}
		out, err := eng.Reflect(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_write",
		Description: "Add, update, or delete one document under a writable root in a single call (#210, #238): pass target_path, full new content (or delete=true), summary, base_sha (for existing files), and optional declared reason. Derives diff and policy automatically; returns refused, applied, waits_for_approval, or waits_for_human.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.WriteRequest) (*mcp.CallToolResult, memory.WriteResponse, error) {
		if err := rejectHumanActor(in.Actor); err != nil {
			return nil, memory.WriteResponse{Outcome: "refused", Reason: err.Error()}, err
		}
		if reqActor := strings.TrimSpace(in.Actor); reqActor != "" && !strings.EqualFold(reqActor, sessionActor) {
			err := fmt.Errorf("%w: sidera_write per-call actor %q differs from MCP session actor %q", memory.ErrForbidden, reqActor, sessionActor)
			return nil, memory.WriteResponse{Outcome: "refused", Reason: err.Error()}, err
		}
		in.Actor = sessionActor
		out, err := eng.Write(ctx, in)
		return nil, out, err
	})

	type RevertToolRequest struct {
		ProposalID     string `json:"proposal_id" jsonschema:"ID of the applied proposal to revert"`
		Reason         string `json:"reason,omitempty" jsonschema:"Optional revert note recorded in audit log and proposal"`
		DeclaredReason string `json:"declared_reason,omitempty" jsonschema:"Optional declared bypass reason for review-gated paths: human_approved or high_confidence"`
		DryRun         bool   `json:"dry_run,omitempty" jsonschema:"Preview revert without mutating disk, DB, or Markdown"`
		SkipSync       bool   `json:"skip_sync,omitempty" jsonschema:"Skip automatic Markdown proposal_store sync before revert"`
		Actor          string `json:"actor,omitempty" jsonschema:"Caller identity (must match MCP session --actor)"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_revert",
		Description: "Revert an applied document change using its pre-write snapshot (#235). Available to worker sessions wherever their write would apply directly (cannot revert human-applied changes or protected/human_only paths).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RevertToolRequest) (*mcp.CallToolResult, memory.ResolveResponse, error) {
		if err := rejectHumanActor(in.Actor); err != nil {
			return nil, memory.ResolveResponse{}, err
		}
		if reqActor := strings.TrimSpace(in.Actor); reqActor != "" && !strings.EqualFold(reqActor, sessionActor) {
			return nil, memory.ResolveResponse{}, fmt.Errorf("%w: sidera_revert per-call actor %q differs from MCP session actor %q", memory.ErrForbidden, reqActor, sessionActor)
		}
		out, err := eng.Resolve(ctx, memory.ResolveRequest{
			Mode:           "single",
			ProposalID:     in.ProposalID,
			Decision:       "revert",
			Reason:         in.Reason,
			DeclaredReason: in.DeclaredReason,
			DryRun:         in.DryRun,
			SkipSync:       in.SkipSync,
			Actor:          sessionActor,
		})
		return nil, out, err
	})

	if resolveEnabled {
		mcp.AddTool(s, &mcp.Tool{
			Name:        "sidera_resolve",
			Description: "Governance execution gate for Human operators and Guardian maintenance agent sessions (promotion_policy=guardian, dry_run). Supports approve, reject, and one-step snapshot revert.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.ResolveRequest) (*mcp.CallToolResult, memory.ResolveResponse, error) {
			if err := rejectHumanActor(in.Actor); err != nil {
				return nil, memory.ResolveResponse{}, err
			}
			// #97b: Never default resolve actor to a privileged name.
			if strings.TrimSpace(in.Actor) == "" {
				in.Actor = sessionActor
			}
			out, err := eng.Resolve(ctx, in)
			return nil, out, err
		})

		mcp.AddTool(s, &mcp.Tool{
			Name:        "sidera_watch",
			Description: "Block until new store events (direct_apply, proposal_pending, proposal_updated, proposal_reverted, curation_updated, signal_misleading, signal_zero_hit) arrive after cursor, or timeout elapses. Keeps MCP timeout bounded (default 55s, max 300s).",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.WatchRequest) (*mcp.CallToolResult, memory.WatchResponse, error) {
			if in.TimeoutSeconds <= 0 {
				in.TimeoutSeconds = 55
			} else if in.TimeoutSeconds > 300 {
				in.TimeoutSeconds = 300
			}
			out, err := eng.Watch(ctx, in)
			return nil, out, err
		})
	}

	return s
}

// RunStdio serves Sidera over standard input/output using MCP StdioTransport.
func RunStdio(ctx context.Context, eng memory.Engine, opts Options) error {
	s := NewServer(eng, opts)
	return s.Run(ctx, &mcp.StdioTransport{})
}
