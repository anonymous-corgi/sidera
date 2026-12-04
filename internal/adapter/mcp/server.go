package mcpadapter

import (
	"context"
	"fmt"
	"strings"

	"github.com/anonymous-corgi/sidera/pkg/memory"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const serverInstructions = `Sidera is a host-agnostic agent memory and knowledge atlas.
Follow progressive disclosure:
1. Start a new context with sidera_catalog (L0 map) to see active scopes, scan_roots (read-only), write_roots (writable), indexed skills/knowledge, and registered external/task tables.
2. Call sidera_recall (L1/L2) to retrieve ranked memories, matching skills/docs, and external/task tables in one shot (supports explain=true, skip_telemetry=true).
3. Call sidera_record to store lessons/facts using 4-way admission (ADD, REINFORCE, SUPERSEDE, NOOP), override feedback, pin/unpin, or archive/restore.
4. Call sidera_discover to presaturate workspaces, index new files, check drift (including untracked files and manifest.json), sync Markdown proposal_store files into local SQLite, recompute links/families, or register external/self-managed task tables.
5. Call sidera_reflect to pull read-only Maintenance diagnostics (mode="diagnose"), manage proposal-level 4-way admission (mode="propose"), record independent typed session evidence (mode="evidence"), or report target usage/accuracy feedback (mode="feedback").
6. sidera_resolve executes governed proposal transitions for Human operators, Guardian maintenance agent sessions (promotion_policy="guardian"), or deterministic quorum settlement (mode="settle_quorum"). Also supports one-step rollback via decision="revert".`

// Options configures the thin MCP server adapter.
type Options struct {
	Version string
	// EnableResolve opts into exposing sidera_resolve and privileged curation
	// writes over MCP (#97b). Default is false (safe for worker sessions).
	EnableResolve bool
	// DisableResolve explicitly disables sidera_resolve (backwards compatible;
	// takes precedence over EnableResolve).
	DisableResolve bool
}

func isRestrictedTargetMutation(in memory.DiscoverRequest) bool {
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "mark_missing" || mode == "remove_curation" {
		return true
	}
	if mode != "upsert_target" {
		return false
	}
	return strings.TrimSpace(in.Role) != "" ||
		strings.TrimSpace(in.Scope) != "" ||
		strings.TrimSpace(in.Title) != "" ||
		strings.TrimSpace(in.Summary) != "" ||
		len(in.Tags) > 0 ||
		strings.TrimSpace(in.PromotionPolicy) != "" ||
		strings.TrimSpace(in.KnowledgeKind) != "" ||
		strings.TrimSpace(in.Volatility) != "" ||
		strings.TrimSpace(in.CanonicalStatus) != "" ||
		strings.TrimSpace(in.SupersededBy) != "" ||
		in.AuthorityWeight != nil ||
		strings.TrimSpace(in.EnrichedSummary) != "" ||
		len(in.Aliases) > 0 ||
		strings.TrimSpace(in.VerifiedAt) != "" ||
		in.MarkEnriched
}

// NewServer constructs an MCP server exposing Sidera's 6 orthogonal Engine verbs
// with zero business logic inside the adapter.
func NewServer(eng memory.Engine, opts Options) *mcp.Server {
	ver := opts.Version
	if ver == "" {
		ver = "0.3.0"
	}
	resolveEnabled := opts.EnableResolve && !opts.DisableResolve

	s := mcp.NewServer(
		&mcp.Implementation{
			Name:    "sidera",
			Version: ver,
		},
		&mcp.ServerOptions{
			Instructions: serverInstructions,
		},
	)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_catalog",
		Description: "Read Sidera's L0 knowledge atlas (scopes, scan/write roots, indexed targets, registered external/task tables, pending proposals) or inspect views: roots, targets, sources, proposals, evidence, audit.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.CatalogRequest) (*mcp.CallToolResult, memory.CatalogResponse, error) {
		out, err := eng.Catalog(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_recall",
		Description: "Search and retrieve ranked memories (with weighted FTS5/CJK trigram, decay, bi-temporal as_of, L2 payload fetch), matching indexed host skills/rules/domains/knowledge targets (with version-family & skill grouping, explain), and registered external/task sources.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.RecallRequest) (*mcp.CallToolResult, memory.RecallResponse, error) {
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = "mcp"
		}
		out, err := eng.Recall(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_record",
		Description: "Store or evolve memories via 4-way admission (auto_check -> ADD/REINFORCE/SUPERSEDE/NOOP), record override feedback, pin/unpin, archive/restore, or batch writes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.RecordRequest) (*mcp.CallToolResult, memory.RecordResponse, error) {
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = "mcp"
		}
		out, err := eng.Record(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_discover",
		Description: "Map the host environment: register scan/write roots, presaturate directories, upsert targets, recompute links/families, check drift (with untracked files & manifest.json), sync Markdown proposals/evidence, or register external/self-managed tables.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.DiscoverRequest) (*mcp.CallToolResult, memory.DiscoverResponse, error) {
		// Opus B1 + #132: restricted worker MCP sessions block privileged target
		// metadata mutations (including role/title/summary/scope/tags/mark_missing).
		if !resolveEnabled && isRestrictedTargetMutation(in) {
			return nil, memory.DiscoverResponse{}, fmt.Errorf("%w: target curation and metadata mutations require guardian/admin privilege; submit a proposal or feedback instead", memory.ErrForbidden)
		}
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = "mcp"
		}
		out, err := eng.Discover(ctx, in)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sidera_reflect",
		Description: "Read-only diagnostic worklist (mode=diagnose), proposal-level 4-way admission (mode=propose), independent typed session evidence (mode=evidence), or target usage/accuracy feedback (mode=feedback: adopted|verified|misleading).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.ReflectRequest) (*mcp.CallToolResult, memory.ReflectResponse, error) {
		if strings.TrimSpace(in.Actor) == "" {
			in.Actor = "mcp"
		}
		out, err := eng.Reflect(ctx, in)
		return nil, out, err
	})

	if resolveEnabled {
		mcp.AddTool(s, &mcp.Tool{
			Name:        "sidera_resolve",
			Description: "Governance execution gate for Human operators, Guardian maintenance agent sessions (promotion_policy=guardian), or deterministic quorum settlement (mode=settle_quorum, dry_run). Supports approve, reject, and one-step snapshot revert.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in memory.ResolveRequest) (*mcp.CallToolResult, memory.ResolveResponse, error) {
			// #97b: Never default resolve actor to a privileged name.
			if strings.TrimSpace(in.Actor) == "" {
				in.Actor = "mcp"
			}
			out, err := eng.Resolve(ctx, in)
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
